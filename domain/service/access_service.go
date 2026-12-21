package service

import (
	"context"
	"fmt"
	"log"
	"nexus-core/domain/entity"
	"nexus-core/global"
	"nexus-core/monitor"
	"nexus-core/persistence/licensekey"
	"nexus-core/persistence/model"
	"nexus-core/secureaccess"
	"time"

	"gorm.io/gorm"
)

// AccessService 负责 Access 相关的业务逻辑（自动绑定、心跳）
type AccessService struct {
	ls *LicenseService
	ns *NodeService
	ps *ProductService
}

func NewAccessService(ls *LicenseService, ns *NodeService, ps *ProductService) *AccessService {
	return &AccessService{ls: ls, ns: ns, ps: ps}
}

// AutoBindResult 返回自动绑定的结果（简化）
type AutoBindResult struct {
	NodeID    uint
	BindingOK bool
}

// HeartbeatResult 携带本次准入使用的授权快照，空掩码也必须返回。
type HeartbeatResult struct {
	OfflineGrace       *secureaccess.Grace    `json:"offline_grace,omitempty"`
	SessionExpiresAt   *time.Time             `json:"session_expires_at,omitempty"`
	NodeID             uint                   `json:"node_id"`
	LicenseID          uint                   `json:"license_id"`
	ProductID          uint                   `json:"product_id"`
	FeatureMask        string                 `json:"feature_mask"`
	EntitlementVersion uint64                 `json:"entitlement_version"`
	ExpiredAt          *time.Time             `json:"expired_at"`
	Online             bool                   `json:"online"`
	PendingControl     *PendingControlSummary `json:"pending_control,omitempty"`
}

// Register 执行自动节点绑定注册逻辑
// 检查许可证，产品，版本之前的支持情况
// 绑定成功后激活许可证
func (s *AccessService) Register(ctx context.Context, cmd AccessCommand) (*RegisterResult, error) {
	deviceCode, licenseKey, productID, versionCode := cmd.DeviceCode, cmd.LicenseKey, cmd.ProductID, cmd.VersionCode
	licenseID, err := licenseIDForKey(global.DB.WithContext(ctx), licenseKey)
	if err != nil {
		return nil, err
	}
	var result *RegisterResult
	if err := enrollmentTransaction(ctx, licenseID, deviceCode, func(tx *gorm.DB) error {
		// Read the live application and only the requested and minimum
		// versions under the enrollment lock, regardless of release history.
		lookup, err := lookupHeartbeat(ctx, tx, productID, versionCode, "")
		if err != nil {
			return WrapInternal("get product failed", err)
		}
		// A deleted product may still have an application policy. Preserve
		// its original denial even when the product join found no row.
		if lookup.product == nil {
			lookup.app, err = application(tx, productID)
			if err != nil {
				return err
			}
		}
		if err := checkAccessPolicy(ctx, lookup.app); err != nil {
			return err
		}
		//验证许可证产品支持
		license, err := GetLicenseEntityByKey(ctx, tx, licenseKey)
		if err != nil {
			return WrapInternal("get license failed", err)
		}
		if license == nil || license.ID != licenseID {
			return accessDenied(ErrorKindBadRequest, "license_invalid", "invalid license")
		}
		if license.ProductID != productID {
			return accessDenied(ErrorKindForbidden, "product_mismatch", fmt.Sprintf("license does not support product id %d", productID))
		}

		//验证产品版本支持
		product := lookup.product
		if product == nil {
			return accessDenied(ErrorKindBadRequest, "product_invalid", "invalid product")
		}
		if err := requireEnabledProduct(product.Status); err != nil {
			return err
		}
		if !product.CheckVersionSupportedByCode(versionCode) {
			return accessDenied(ErrorKindBadRequest, "version_unsupported", "version not supported")
		}

		// 检查许可证状态
		toActivate := false
		currentStatus := license.CalculateStatus(time.Now())
		switch currentStatus {
		case entity.StatusInactive:
			//尝试激活许可证
			if !license.Activate(time.Now()) || !license.IsActive() {
				return accessDenied(ErrorKindConflict, "activation_failed", "license activation failed")
			}
			toActivate = true
		case entity.StatusActive:
		case entity.StatusExpired:
			return accessDenied(ErrorKindConflict, "license_expired", "license not available")
		case entity.StatusRevoked:
			return accessDenied(ErrorKindConflict, "license_revoked", "license not available")
		}

		prior, err := enrollmentNode(tx, deviceCode)
		if err != nil {
			return err
		}
		fresh := prior.ID == 0 || prior.DeletedAt.Valid
		node := ToEntityNode(&prior)
		wasForced := !fresh && node.Status == entity.NodeStatusForcedOffline
		if fresh {
			newNode := &model.Node{DeviceCode: deviceCode, Status: entity.NodeStatusNormal}
			if err := insertFreshNode(ctx, tx, newNode, prior); err != nil {
				return err
			}
			node = ToEntityNode(newNode)
		} else if wasForced {
			if err := restoreNodeOnline(ctx, tx, node.ID, nil, "register_restore_online"); err != nil {
				return err
			}
		} else if !node.IsValid() {
			return invalidAccessNode(node.Status)
		}

		result = &RegisterResult{
			NodeID:            node.ID,
			LicenseID:         license.ID,
			ProductID:         productID,
			LicenseKeyHint:    licenseKeyHint(license.LicenseKey),
			LicenseStatus:     int(license.Status),
			FeatureMask:       license.FeatureMask,
			ExpiredAt:         license.ExpiredAt,
			MaxNodes:          license.MaxNodes,
			MaxConcurrent:     license.MaxConcurrent,
			HeartbeatInterval: int(heartbeatInterval / time.Second),
		}
		if fresh {
			if err := bindNewRegistration(ctx, tx, license, result, cmd.RequestSession); err != nil {
				return err
			}
		} else {
			result.BindingEstablished, err = bindNodeToLicense(ctx, tx, node.ID, license, productID)
			if err != nil {
				return err
			}
		}
		result.CurrentNodeCount = license.CurrentNodeCount

		if toActivate {
			activation := tx.Model(&model.License{}).
				Where("id = ? AND lifecycle_version = ? AND status = ?", license.ID, license.LifecycleVersion, entity.StatusInactive).
				Updates(map[string]interface{}{
					"activated_at":      license.ActivatedAt,
					"expired_at":        license.ExpiredAt,
					"status":            int(license.Status),
					"lifecycle_version": gorm.Expr("lifecycle_version + 1"),
				})
			if activation.Error != nil {
				return WrapInternal("update license activation failed", activation.Error)
			}
			if activation.RowsAffected != 1 {
				return accessDenied(ErrorKindConflict, "registration_changed", "license changed during activation, retry registration")
			}
			license.LifecycleVersion++
		}

		result.EntitlementVersion = license.LifecycleVersion + 1
		if !fresh {
			if err := enrollDevice(ctx, tx, result, wasForced); err != nil {
				return err
			}
			if cmd.RequestSession {
				if err := issueAccessSession(tx, result, cmd.PreviousSession); err != nil {
					return err
				}
			}
		}
		if ControlEnabled() {
			token, err := issueControlToken(tx, node.ID, license.ID, cmd.NodeToken)
			if err != nil {
				return err
			}
			result.NodeToken = token
		}
		// Only a successful access registration clears this binding's gate.
		// A manual bind or another device's registration cannot restart it.
		if !fresh {
			if err := tx.Model(&model.NodeLicenseBinding{}).
				Where("node_id = ? AND license_id = ? AND status = ? AND license_forced_offline = ?", node.ID, license.ID, entity.BindingStatusBound, true).
				UpdateColumn("license_forced_offline", false).Error; err != nil {
				return WrapInternal("resume license binding failed", err)
			}
		}
		return recordAuditLog(ctx, tx, "node", node.ID, "register", map[string]interface{}{
			"session_issued": cmd.RequestSession,
			"license_id":     license.ID,
			"product_id":     productID,
		})
	}); err != nil {
		return nil, err
	}
	return result, nil
}

func invalidAccessNode(status int) error {
	if status == entity.NodeStatusBanned {
		return accessDenied(ErrorKindForbidden, "node_banned", "invalid node")
	}
	return accessDenied(ErrorKindForbidden, "node_inactive", "invalid node")
}

// Heartbeat 处理心跳逻辑
func (s *AccessService) Heartbeat(ctx context.Context, deviceCode string, productID uint, versionCode string, licenseKey string) (*HeartbeatResult, error) {
	return s.heartbeat(ctx, deviceCode, productID, versionCode, licenseKey, "")
}

func (s *AccessService) HeartbeatSession(ctx context.Context, deviceCode string, productID uint, versionCode, token string) (*HeartbeatResult, error) {
	if token == "" {
		return nil, invalidAccessSession()
	}
	return s.heartbeat(ctx, deviceCode, productID, versionCode, "", token)
}

func (s *AccessService) heartbeat(ctx context.Context, deviceCode string, productID uint, versionCode, licenseKey, sessionToken string) (*HeartbeatResult, error) {
	binding, err := confirmHeartbeat(ctx, deviceCode, productID, versionCode, licenseKey, sessionToken)
	if err != nil {
		return nil, err
	}

	return heartbeatResult(ctx, binding, sessionToken)
}

func heartbeatResult(ctx context.Context, binding *confirmedHeartbeat, sessionToken string) (*HeartbeatResult, error) {
	// A confirmed heartbeat remains successful even if the optional command
	// summary is temporarily unavailable. Retry the summary on the next beat.
	pendingControl, err := getPendingControlSummary(ctx, binding.NodeLicenseBinding)
	if err != nil {
		log.Printf("pending control summary unavailable for node %d", binding.NodeID)
	}
	result := &HeartbeatResult{
		NodeID:             binding.NodeID,
		LicenseID:          binding.license.ID,
		ProductID:          binding.license.ProductID,
		FeatureMask:        binding.license.FeatureMask,
		EntitlementVersion: binding.license.LifecycleVersion + 1,
		ExpiredAt:          binding.license.ExpiredAt,
		Online:             true,
		PendingControl:     pendingControl,
	}
	if sessionToken != "" {
		expires := time.Unix(0, binding.SessionExpiresNS).UTC()
		result.SessionExpiresAt = &expires
	}
	return result, nil
}

// 复用已通过校验的同一份授权，避免二次读取拼出不一致的版本与权益。
type confirmedHeartbeat struct {
	*model.NodeLicenseBinding
	license *entity.License
}

func requireHeartbeatLicense(license *entity.License, now time.Time) error {
	switch license.CalculateStatus(now) {
	case entity.StatusActive:
		return nil
	case entity.StatusExpired:
		if !global.DatabaseSeatsEnabled() {
			monitor.GlobalMonitor.ExpireDue()
		}
		return accessDenied(ErrorKindConflict, "license_expired", "license expired")
	case entity.StatusRevoked:
		return accessDenied(ErrorKindForbidden, "license_revoked", "invalid license")
	default:
		return accessDenied(ErrorKindConflict, "license_inactive", "license not active")
	}
}

func confirmHeartbeat(ctx context.Context, deviceCode string, productID uint, versionCode, licenseKey, sessionToken string) (*confirmedHeartbeat, error) {
	seatLifecycle.RLock()
	defer seatLifecycle.RUnlock()

	db := global.DB.WithContext(ctx)
	licenseID, err := resolveHeartbeat(ctx, db, productID, versionCode, licenseKey, sessionToken)
	if err != nil {
		return nil, err
	}
	release, err := seatAdmissions.acquire(ctx, licenseID)
	if err != nil {
		return nil, err
	}
	defer release()

	binding, err := admitHeartbeat(ctx, db, licenseID, productID, deviceCode, licenseKey, sessionToken)
	if err == nil && !global.DatabaseSeatsEnabled() {
		binding.publishSeat()
	}
	return binding, err
}

func (b *confirmedHeartbeat) publishSeat() {
	seat := monitor.NewOnlineNodeKey(b.license.ProductID, b.NodeID, b.license.ID)
	monitor.GlobalMonitor.HeartBeatUntil(seat.Key(), seatTimeout, b.license.ExpiredAt)
}

func resolveHeartbeat(ctx context.Context, db *gorm.DB, productID uint, versionCode, licenseKey, sessionToken string) (uint, error) {
	lookup, err := lookupHeartbeat(ctx, db, productID, versionCode, sessionToken)
	if err != nil {
		return 0, WrapInternal("get product failed", err)
	}
	return validateHeartbeatLookup(ctx, db, lookup, versionCode, licenseKey, sessionToken)
}

func validateHeartbeatLookup(ctx context.Context, db *gorm.DB, lookup heartbeatLookup, versionCode, licenseKey, sessionToken string) (uint, error) {
	product := lookup.product
	if product == nil {
		return 0, accessDenied(ErrorKindBadRequest, "product_invalid", "invalid product")
	}
	if err := requireEnabledProduct(product.Status); err != nil {
		return 0, err
	}
	if !product.CheckVersionSupportedByCode(versionCode) {
		return 0, accessDenied(ErrorKindBadRequest, "version_unsupported", "product version not supported")
	}

	if err := checkAccessPolicy(ctx, lookup.app); err != nil {
		return 0, err
	}
	return heartbeatLicenseID(db, lookup.sessionLicenseID, licenseKey, sessionToken)
}

// The caller owns the license slot through commit and seat publication.
func admitHeartbeat(ctx context.Context, db *gorm.DB, licenseID, productID uint, deviceCode, licenseKey, sessionToken string) (*confirmedHeartbeat, error) {
	snapshot, err := readHeartbeatGrant(db, licenseID, deviceCode)
	if err != nil {
		return nil, WrapInternal("get license failed", err)
	}
	return admitHeartbeatSnapshot(ctx, db, snapshot, productID, deviceCode, licenseKey, sessionToken, false)
}

// claimedTx means the SQLite replay transaction already protects this write.
func admitHeartbeatSnapshot(ctx context.Context, db *gorm.DB, snapshot *heartbeatGrant, productID uint, deviceCode, licenseKey, sessionToken string, claimedTx bool) (*confirmedHeartbeat, error) {
	var err error
	license := hydrateLicenseEntity(&snapshot.License)
	if license.ID == 0 || (sessionToken == "" && license.LicenseKey != licensekey.Storage(db, licenseKey)) {
		if sessionToken != "" {
			return nil, invalidAccessSession()
		}
		return nil, accessDenied(ErrorKindBadRequest, "license_invalid", "invalid license")
	}
	if license.ProductID != productID {
		return nil, accessDenied(ErrorKindForbidden, "product_mismatch", "product not supported")
	}

	if err := requireHeartbeatLicense(license, time.Now()); err != nil {
		return nil, err
	}

	row := &snapshot.Node
	if row.ID == 0 {
		if sessionToken != "" {
			return nil, invalidAccessSession()
		}
		return nil, accessDenied(ErrorKindNotFound, "node_not_found", "node not found")
	}
	node := ToEntityNode(row)
	if node.Status == entity.NodeStatusForcedOffline {
		return nil, accessDenied(ErrorKindForbidden, "node_forced_offline", "node forced offline")
	}
	if !node.IsValid() {
		return nil, invalidAccessNode(node.Status)
	}

	binding := snapshot.Binding
	if sessionToken != "" && (binding.ID == 0 || binding.SessionTokenHash != sessionDigest(sessionToken)) {
		return nil, invalidAccessSession()
	}
	if binding.ID == 0 {
		return nil, accessDenied(ErrorKindNotFound, "binding_missing", "binding not found")
	}
	if binding.Status != int(entity.BindingStatusBound) {
		return nil, accessDenied(ErrorKindConflict, "binding_unbound", "binding not bound")
	}

	if p := proofOf(ctx); p != nil && !p.matches(&binding) {
		return nil, invalidDevice()
	}
	if binding.LicenseForcedOffline {
		return nil, accessDenied(ErrorKindForbidden, "license_forced_offline", "register this device again for the license")
	}

	seat := monitor.NewOnlineNodeKey(productID, node.ID, license.ID)
	shared := global.DatabaseSeatsEnabled()
	if !shared {
		monitor.GlobalMonitor.ExpireDue()
		if !license.ValidateConcurrentLimit(monitor.GlobalStat.CountOtherSeats(seat)) {
			return nil, accessDenied(ErrorKindConflict, "seat_limit_reached", "maximum concurrent exceeded")
		}
	}

	// In shared mode this callback runs only after the database admission lock.
	commitHeartbeat := func(tx *gorm.DB) error {
		now := time.Now()
		if shared {
			if err := requireAccessPolicy(ctx, tx, productID); err != nil {
				return err
			}
		}
		if sessionToken != "" && !shared {
			if err := refreshAccessSession(tx, &binding, sessionToken, now); err != nil {
				return err
			}
		}
		// The session deadline is durable on every success. Only coalesce the
		// device timestamp for an already admitted seat under the local barrier.
		if !shared && sessionToken != "" && recentNodeHeartbeat(row, now) &&
			!ControlEnabled() && monitor.GlobalStat.HasOnlineNode(seat.Key()) {
			return nil
		}
		// A heartbeat is telemetry, not a change to node management metadata.
		// Leave the updated_at index and updated_by untouched.
		var result *gorm.DB
		if claimedTx {
			result = tx.Exec(`UPDATE node SET last_seen_at = ?, online_at = COALESCE(online_at, ?)
        WHERE id = ? AND device_code = ? AND status = ? AND deleted_at IS NULL`, now, now, node.ID, deviceCode, entity.NodeStatusNormal)
		} else {
			result = tx.Model(&model.Node{}).
				Where("id = ? AND device_code = ? AND status = ?", node.ID, deviceCode, entity.NodeStatusNormal).
				UpdateColumns(map[string]any{
					"last_seen_at": now,
					"online_at":    gorm.Expr("COALESCE(online_at, ?)", now),
				})
		}
		if result.Error != nil {
			return WrapInternal("update node heartbeat failed", result.Error)
		}
		if result.RowsAffected == 0 {
			// MySQL may report zero changes for two writes in one timestamp tick.
			var matched int64
			if err := tx.Model(&model.Node{}).
				Where("id = ? AND device_code = ? AND status = ? AND last_seen_at >= ?", node.ID, deviceCode, entity.NodeStatusNormal, now.Truncate(time.Second)).
				Count(&matched).Error; err != nil {
				return WrapInternal("verify node heartbeat failed", err)
			}
			if matched == 0 {
				return accessDenied(ErrorKindConflict, "node_inactive", "node is no longer active")
			}
		}
		return nil
	}
	if shared {
		err = commitSharedHeartbeat(db, license, &binding, sessionToken, commitHeartbeat)
	} else if sessionToken != "" && !claimedTx {
		err = db.Transaction(commitHeartbeat)
	} else {
		err = commitHeartbeat(db)
	}
	if err != nil {
		return nil, err
	}
	return &confirmedHeartbeat{NodeLicenseBinding: &binding, license: license}, nil
}

// Repeated sends cannot postpone the next write indefinitely: measure
// from the last persisted observation, never from an in-memory retry.
func recentNodeHeartbeat(row *model.Node, now time.Time) bool {
	if row.OnlineAt == nil || row.LastSeenAt == nil {
		return false
	}
	age := now.Sub(*row.LastSeenAt)
	return age >= 0 && age < time.Second
}

func getPendingControlSummary(ctx context.Context, binding *model.NodeLicenseBinding) (*PendingControlSummary, error) {
	summary := &PendingControlSummary{CommandIDs: []uint{}}
	if !ControlEnabled() {
		return summary, nil
	}

	db := global.DB.WithContext(ctx)
	scope, err := loadServiceScope(db, binding.LicenseID)
	if err != nil {
		return nil, err
	}
	if scope.Mode == scopeNone {
		return summary, nil
	}
	services := db.Model(&model.ControlService{}).Select("identifier").
		Where("status = ? AND (product_id IS NULL OR product_id = ?)", ControlServiceStatusEnabled, scope.ProductID)
	if scope.Mode == scopeAllowlist {
		services = services.Where("identifier IN ?", scope.ServiceIdentifiers)
	}

	// Count and page the same filtered set. A newer, disallowed command must
	// neither disclose its ID nor crowd an allowed one out of the top ten.
	var rows []struct {
		ID    uint
		Total int
	}
	if err := inFlightCommands(db).
		Select("id, COUNT(*) OVER () AS total").
		Where("node_id = ? AND binding_id = ?", binding.NodeID, binding.ID).
		Where("service_identifier IN (?)", services).
		Order("id DESC").Limit(10).Find(&rows).Error; err != nil {
		return nil, WrapInternal("list pending control commands failed", err)
	}
	for _, row := range rows {
		summary.Count = row.Total
		summary.CommandIDs = append(summary.CommandIDs, row.ID)
	}
	return summary, nil
}
