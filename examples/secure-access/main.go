// Command secure-access checks one encrypted heartbeat or maintains a subscription.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"nexus-core/secureclient"
)

func main() {
	if err := run(); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}

func run() error {
	var cfg secureclient.Options
	profile := flag.String("profile", "", "trusted application profile JSON")
	flag.StringVar(&cfg.StateDir, "state", "", "private directory for one binding")
	flag.StringVar(&cfg.Device, "device", "", "stable code (defaults to an application-specific device public key ID)")
	flag.StringVar(&cfg.Version, "version", "1.0.0", "product version")
	flag.StringVar(&cfg.URL, "url", "http://127.0.0.1:8080/access/secure", "HTTPS, WSS or MQTT endpoint")
	flag.StringVar(&cfg.MQTTChannel, "channel", "", "MQTT channel")
	flag.StringVar(&cfg.MQTTPrefix, "prefix", "nexus/access/v1", "MQTT topic prefix")
	flag.DurationVar(&cfg.Grace, "grace", 0, "opt in to bounded signed grace, e.g. 120s (watch only)")
	watch := flag.Bool("watch", false, "automatic enrollment and continuous v2 heartbeat")
	stdin := flag.Bool("key-stdin", false, "read the initial License Key from the first line of stdin")
	compact := flag.Bool("compact", false, "use v2 for a one-shot check")
	op := flag.String("op", "heartbeat", "one-shot activate, register, resume or heartbeat")
	flag.Parse()
	if flag.NArg() != 0 || (*watch && *op != "heartbeat") {
		return errors.New("unexpected argument or -op with -watch")
	}
	raw, err := os.ReadFile(*profile)
	if err != nil || json.Unmarshal(raw, &cfg.Profile) != nil {
		return errors.New("invalid trusted application profile")
	}
	cfg.LicenseKey = os.Getenv("NEXUS_LICENSE_KEY")
	cfg.DeviceGrant = os.Getenv("NEXUS_DEVICE_GRANT")
	os.Unsetenv("NEXUS_LICENSE_KEY")
	os.Unsetenv("NEXUS_DEVICE_GRANT")
	if *stdin {
		scan := bufio.NewScanner(os.Stdin)
		if !scan.Scan() || scan.Text() == "" {
			return errors.New("expected License Key on stdin")
		}
		cfg.LicenseKey = scan.Text()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	active := false
	report := func(s secureclient.Status) {
		if !s.Active() {
			if active {
				fmt.Println("heartbeat online=false paused=true")
			}
			active = false
			return
		}
		active = true
		if s.Offline {
			fmt.Println("heartbeat online=false grace=true")
			return
		}
		fmt.Printf("heartbeat online=true product_id=%d node_id=%d license_id=%d entitlement_version=%d\n", s.ProductID, s.NodeID, s.LicenseID, s.EntitlementVersion)
	}
	if *watch {
		return secureclient.Run(ctx, cfg, report)
	}
	return secureclient.Once(ctx, cfg, *op, *compact, report)
}
