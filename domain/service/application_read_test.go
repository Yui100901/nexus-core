package service

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"
	"nexus-core/secureaccess"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// Signal entry into the waiter's select without relying on a scheduling delay.
type applicationWaitContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *applicationWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func waitForLookup(t *testing.T, db *sql.DB, waits int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for db.Stats().WaitCount < waits {
		if time.Now().After(deadline) {
			t.Fatal("application lookup did not wait for the connection")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestApplicationReadSharesOnlyPendingLookup(t *testing.T) {
	t.Setenv("NEXUS_ACCESS_KEY_DIR", t.TempDir())
	f := newFlowFixture(t, 1, 1, 24)
	policy, err := ConfigureAccess(t.Context(), f.product.ID, "enable")
	requireSeatSuccess(t, err)
	profile := *policy.Profile
	defer legacyAccess.keyCache.Delete(profile)
	device, err := secureaccess.NewKeys()
	requireSeatSuccess(t, err)
	raw, _, err := secureaccess.SealCompactRequest(profile, device.Signing, secureaccess.Request{Op: "register", Data: []byte("{}")})
	requireSeatSuccess(t, err)
	db, err := f.db.DB()
	requireSeatSuccess(t, err)
	identity, ok := repository.Use(f.db).SingleSQLitePool()
	if !ok {
		t.Fatal("expected a single SQLite connection")
	}
	var selects atomic.Int32
	requireSeatSuccess(t, f.db.Callback().Row().Before("gorm:row").Register("test:profile", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "FROM access_application WHERE app_key") {
			selects.Add(1)
			if _, ok := pendingApplications.Load(applicationReadKey{identity, profile.AppKey}); ok {
				t.Error("lookup still accepting callers during SELECT")
			}
		}
	}))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pin, err := db.Conn(ctx)
	requireSeatSuccess(t, err)
	defer pin.Close()
	start := func(ctx context.Context, msg []byte) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, _, err := OpenSecure(ctx, profile.AppKey, msg)
			done <- err
		}()
		return done
	}
	before := db.Stats().WaitCount
	first := start(ctx, raw)
	waitForLookup(t, db, before+1)
	join := func(ctx context.Context, msg []byte) <-chan error {
		c := &applicationWaitContext{Context: ctx, waiting: make(chan struct{})}
		result := start(c, msg)
		select {
		case <-c.waiting:
		case <-ctx.Done():
			t.Fatal("waiter failed to join")
		}
		return result
	}
	second := join(ctx, raw)
	invalid := join(ctx, []byte("{}"))
	wait, stop := context.WithCancel(ctx)
	cancelled := join(wait, raw)
	stop()
	if !errors.Is(<-cancelled, context.Canceled) {
		t.Fatal("cancelled waiter accepted")
	}
	requireSeatSuccess(t, pin.Close())
	requireSeatSuccess(t, <-first)
	requireSeatSuccess(t, <-second)
	assertAppErrorKind(t, <-invalid, ErrorKindForbidden)
	if selects.Load() != 1 {
		t.Fatalf("got %d lookups, want one", selects.Load())
	}

	_, err = ConfigureAccess(ctx, f.product.ID, "rotate")
	requireSeatSuccess(t, err)
	_, _, err = OpenSecure(ctx, profile.AppKey, raw)
	assertAppErrorKind(t, err, ErrorKindForbidden)
	if selects.Load() != 2 {
		t.Fatal("reused an old application read after rotation")
	}
}

func TestApplicationReadCancellationAndIsolation(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	app := model.AccessApplication{ProductID: 1, AppKey: randomID(), SigningKey: "first", EncryptionKey: "second"}
	open := func(app model.AccessApplication) *gorm.DB {
		db, err := gorm.Open(sqlite.Open(":memory:"))
		requireSeatSuccess(t, err)
		pool, err := db.DB()
		requireSeatSuccess(t, err)
		pool.SetMaxOpenConns(1)
		t.Cleanup(func() { pool.Close() })
		requireSeatSuccess(t, db.AutoMigrate(&model.AccessApplication{}))
		requireSeatSuccess(t, db.Create(&app).Error)
		return db
	}
	db := open(app)
	other := app
	other.ProductID++
	second := open(other)
	pool, err := db.DB()
	requireSeatSuccess(t, err)
	pin, err := pool.Conn(ctx)
	requireSeatSuccess(t, err)
	defer pin.Close()
	start := func(ctx context.Context, key string) <-chan error {
		done := make(chan error, 1)
		go func() {
			p, err := readApplication(ctx, db, key)
			if err == nil && p != applicationProfile(app) {
				t.Error("wrong application")
			}
			done <- err
		}()
		return done
	}
	before := pool.Stats().WaitCount
	leader, cancel := context.WithCancel(ctx)
	first := start(leader, app.AppKey)
	waitForLookup(t, pool, before+1)
	c := &applicationWaitContext{Context: ctx, waiting: make(chan struct{})}
	live := start(c, app.AppKey)
	select {
	case <-c.waiting:
	case <-ctx.Done():
		t.Fatal("waiter failed to join")
	}
	missing := start(ctx, randomID())
	waitForLookup(t, pool, before+2)
	p, err := readApplication(ctx, second, app.AppKey)
	requireSeatSuccess(t, err)
	if p != applicationProfile(other) {
		t.Fatal("crossed connection pools")
	}
	cancel()
	if !errors.Is(<-first, context.Canceled) {
		t.Fatal("leader cancellation ignored")
	}
	waitForLookup(t, pool, before+3)
	requireSeatSuccess(t, pin.Close())
	requireSeatSuccess(t, <-live)
	if !errors.Is(<-missing, sql.ErrNoRows) {
		t.Fatal("mixed up application keys")
	}
}
