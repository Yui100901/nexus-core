package service

import (
	"context"
	"errors"
	"nexus-core/global"
	"nexus-core/monitor"
	"nexus-core/persistence/model"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"nexus-core/domain/entity"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

//
// @Author yfy2001
// @Date 2026/1/19 14 49
//

// LicenseService 提供许可证相关的业务逻辑服务
// 包括许可证的创建、更新、查询、激活和验证等功能
type LicenseService struct {
}

// NewLicenseService 创建新的许可证服务实例
func NewLicenseService() *LicenseService {
	return &LicenseService{}
}

// CreateLicense 创建单个许可证
func (s *LicenseService) CreateLicense(ctx context.Context, cmd CreateLicenseCommand) (*IssuedLicenseData, error) {
	if err := validateCreateLicenseCommand(cmd); err != nil {
		return nil, err
	}
	var product model.Product
	if err := global.DB.WithContext(ctx).Model(&model.Product{}).Where("id = ?", cmd.ProductID).First(&product).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound("product not found")
		}
		return nil, WrapInternal("get product failed", err)
	}
	license := &model.License{
		ProductID:     product.ID,
		LicenseKey:    strings.ReplaceAll(uuid.New().String(), "-", ""),
		ValidityHours: cmd.ValidityHours,
		ActivatedAt:   nil,
		ExpiredAt:     nil,
		Status:        int(entity.StatusInactive), //默认未激活
		MaxNodes:      cmd.MaxNodes,
		MaxConcurrent: cmd.MaxConcurrent,
		FeatureMask:   cmd.FeatureMask,
		Remark:        cmd.Remark,
	}
	if err := global.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := licenseRepo.Create(ctx, tx, license); err != nil {
			return WrapInternal("create license failed", err)
		}
		return auditIssuance(ctx, tx, license, false)
	}); err != nil {
		return nil, err
	}
	return toIssuedLicenseData(license), nil
}

func (s *LicenseService) BatchCreateLicenses(ctx context.Context, cmd BatchCreateLicenseCommand) ([]IssuedLicenseData, error) {
	if err := validateBatchCreateLicenseCommand(cmd); err != nil {
		return nil, err
	}

	var product model.Product
	if err := global.DB.WithContext(ctx).Model(&model.Product{}).Where("id = ?", cmd.ProductID).First(&product).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound("product not found")
		}
		return nil, WrapInternal("get product failed", err)
	}

	licenses := make([]model.License, 0, cmd.Count)
	for i := 0; i < cmd.Count; i++ {
		licenses = append(licenses, model.License{
			ProductID:     product.ID,
			LicenseKey:    strings.ReplaceAll(uuid.New().String(), "-", ""),
			ValidityHours: cmd.ValidityHours,
			Status:        int(entity.StatusInactive),
			MaxNodes:      cmd.MaxNodes,
			MaxConcurrent: cmd.MaxConcurrent,
			FeatureMask:   cmd.FeatureMask,
			Remark:        cmd.Remark,
		})
	}

	if err := global.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&licenses).Error; err != nil {
			return WrapInternal("batch create licenses failed", err)
		}
		for i := range licenses {
			if err := auditIssuance(ctx, tx, &licenses[i], true); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	data := make([]IssuedLicenseData, 0, len(licenses))
	for i := range licenses {
		data = append(data, *toIssuedLicenseData(&licenses[i]))
	}
	return data, nil
}

// Only persist entitlement fields. The raw key and free-form notes stay out of the audit.
func auditIssuance(ctx context.Context, tx *gorm.DB, row *model.License, batch bool) error {
	return recordAuditLog(ctx, tx, "license", row.ID, "create", map[string]any{
		"product_id": row.ProductID, "batch_create": batch, "validity_hours": row.ValidityHours,
		"max_nodes": row.MaxNodes, "max_concurrent": row.MaxConcurrent, "status": row.Status,
		"feature_mask": row.FeatureMask,
	})
}

// ForceOfflineLicense blocks each bound device until its next successful
// registration. This includes key-only clients and sessions with no live seat.
func (s *LicenseService) ForceOfflineLicense(ctx context.Context, licenseID uint) error {
	if licenseID == 0 {
		return ErrBadRequest("id is required")
	}
	return changeLicenseSeats(ctx, licenseID, licenseSeats(licenseID), func(tx *gorm.DB) error {
		var license model.License
		err := tx.Select("id").Take(&license, licenseID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("license not found")
		}
		if err != nil {
			return WrapInternal("get license failed", err)
		}

		// Fence heartbeats already past preflight in another instance, even
		// when a registration clears the flag again before they commit.
		result := tx.Model(&model.NodeLicenseBinding{}).
			Where("license_id = ? AND status = ? AND license_forced_offline = ?", licenseID, entity.BindingStatusBound, false).
			UpdateColumns(map[string]any{
				"license_forced_offline": true,
				"session_token_hash":     "",
				"session_expires_ns":     0,
				"seat_until_ns":          0,
				"seat_epoch":             gorm.Expr("seat_epoch + 1"),
			})
		if result.Error != nil {
			return WrapInternal("force license offline failed", result.Error)
		}
		if result.RowsAffected == 0 {
			return nil
		}
		return recordAuditLog(ctx, tx, "license", licenseID, "force_offline", map[string]any{
			"affected_bindings": result.RowsAffected,
		})
	})
}

// RevokeLicense 吊销与审计同事务提交，保留任何已经提交的时长变更。
func (s *LicenseService) RevokeLicense(ctx context.Context, licenseID uint) error {
	return changeLicenseSeats(ctx, licenseID, licenseSeats(licenseID), func(tx *gorm.DB) error {
		result := tx.Model(&model.License{}).Where("id = ? AND status <> ?", licenseID, entity.StatusRevoked).
			Updates(map[string]any{
				"status":            entity.StatusRevoked,
				"lifecycle_version": gorm.Expr("lifecycle_version + 1"),
			})
		if result.Error != nil {
			return WrapInternal("revoke license failed", result.Error)
		}
		if result.RowsAffected == 0 {
			var existing model.License
			err := tx.Select("id").First(&existing, licenseID).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound("license not found")
			}
			if err != nil {
				return WrapInternal("get license failed", err)
			}
			return nil
		}
		if err := invalidateBindingAccess(tx.Where("license_id = ?", licenseID)); err != nil {
			return err
		}
		return recordAuditLog(ctx, tx, "license", licenseID, "revoke", nil)
	})
}

func (s *LicenseService) RestoreLicense(ctx context.Context, cmd RestoreLicenseCommand) (*LicenseData, error) {
	if cmd.ID == 0 {
		return nil, ErrBadRequest("id is required")
	}

	db := global.DB.WithContext(ctx)
	var license model.License
	err := db.Where("id = ?", cmd.ID).First(&license).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound("license not found")
	}
	if err != nil {
		return nil, WrapInternal("get license failed", err)
	}
	if license.Status != int(entity.StatusRevoked) {
		license.Status = int(ToEntityLicense(&license).CalculateStatus(time.Now()))
		return toLicenseData(ToEntityLicense(&license)), nil
	}

	status := entity.StatusInactive
	if license.ActivatedAt != nil {
		status = entity.StatusActive
		if license.ExpiredAt != nil && time.Now().After(*license.ExpiredAt) {
			status = entity.StatusExpired
		}
	}

	unlock, err := lockLicense(ctx, cmd.ID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	err = db.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&model.License{}).
			Where("id = ? AND lifecycle_version = ? AND status = ?", license.ID, license.LifecycleVersion, entity.StatusRevoked).
			Updates(map[string]any{
				"status":            status,
				"lifecycle_version": gorm.Expr("lifecycle_version + 1"),
			})
		if result.Error != nil {
			return WrapInternal("restore license failed", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrConflict("license changed during restore")
		}
		return recordAuditLog(ctx, tx, "license", license.ID, "restore", map[string]any{"status": status})
	})
	if err != nil {
		return nil, err
	}
	license.Status = int(status)
	return toLicenseData(ToEntityLicense(&license)), nil
}

// UpdateLicense 只写入已提供的字段。校验失败时不执行任何 SQL。
func (s *LicenseService) UpdateLicense(ctx context.Context, cmd UpdateLicenseCommand) error {
	if cmd.ID == 0 {
		return ErrBadRequest("id is required")
	}
	updates := make(map[string]any)
	if cmd.MaxNodes != nil {
		if *cmd.MaxNodes < 0 {
			return ErrBadRequest("max_nodes must be greater than or equal to 0")
		}
		updates["max_nodes"] = *cmd.MaxNodes
	}
	if cmd.MaxConcurrent != nil {
		if *cmd.MaxConcurrent < 0 {
			return ErrBadRequest("max_concurrent must be greater than or equal to 0")
		}
		updates["max_concurrent"] = *cmd.MaxConcurrent
	}
	if cmd.FeatureMask != nil {
		if err := validateFeatureMask(*cmd.FeatureMask); err != nil {
			return err
		}
		updates["feature_mask"] = *cmd.FeatureMask
	}
	if cmd.ClearRemark && cmd.Remark != nil {
		return ErrBadRequest("cannot set and clear remark together")
	}
	if cmd.ClearRemark {
		updates["remark"] = nil
	} else if cmd.Remark != nil {
		updates["remark"] = *cmd.Remark
	}
	if len(updates) == 0 {
		return ErrBadRequest("at least one license field is required")
	}

	audit := make(map[string]any, len(updates))
	for name, value := range updates {
		if name == "remark" {
			audit["remark_changed"] = true
			continue
		}
		audit[name] = value
	}
	// 与续期共用单调版本，确保功能和到期时间属于同一已提交的授权快照。
	if cmd.FeatureMask != nil {
		updates["lifecycle_version"] = gorm.Expr("lifecycle_version + 1")
	}
	// Serialize a new quota with the entire heartbeat, including the read of
	// the previous limit. Never change the local monitor before commit.
	limit := 0
	if cmd.MaxConcurrent != nil {
		limit = *cmd.MaxConcurrent
	}
	unlock, err := lockLicense(ctx, cmd.ID)
	if err != nil {
		return err
	}
	defer unlock()
	shared := global.DatabaseSeatsEnabled()
	err = global.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&model.License{}).Where("id = ?", cmd.ID).Updates(updates)
		if result.Error != nil {
			return WrapInternal("update license failed", result.Error)
		}
		if result.RowsAffected == 0 {
			// MySQL may report zero affected rows when a patch repeats the current values.
			var count int64
			if err := tx.Model(&model.License{}).Where("id = ?", cmd.ID).Count(&count).Error; err != nil {
				return WrapInternal("get license failed", err)
			}
			if count == 0 {
				return ErrNotFound("license not found")
			}
			return nil
		}
		if shared && limit > 0 {
			if err := enforceSharedSeatLimit(tx, cmd.ID, limit); err != nil {
				return err
			}
		}
		return recordAuditLog(ctx, tx, "license", cmd.ID, "update", audit)
	})
	if err == nil && !shared && limit > 0 {
		monitor.GlobalMonitor.EnforceLicenseLimit(cmd.ID, limit)
	}
	return err
}

// RemoveBindings 移除许可证的所有绑定关系
func (s *LicenseService) RemoveBindings(ctx context.Context, id uint) error {
	return changeLicenseSeats(ctx, id, licenseSeats(id), func(tx *gorm.DB) error {
		var license model.License
		err := tx.Where("id = ?", id).First(&license).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("license not found")
		}
		if err != nil {
			return WrapInternal("get license failed", err)
		}
		if err := tx.Model(&model.NodeLicenseBinding{}).
			Where("license_id = ? AND status = ?", id, entity.BindingStatusBound).
			Updates(unbindFields()).Error; err != nil {
			return WrapInternal("remove license bindings failed", err)
		}
		if err := invalidateLicenseCommands(tx, []uint{id}); err != nil {
			return err
		}
		if err := resetLicenseNodeCount(ctx, tx, id); err != nil {
			return WrapInternal("reset license node count failed", err)
		}
		return recordAuditLog(ctx, tx, "license", id, "remove_bindings", nil)
	})
}

// DeleteLicense 删除许可证
func (s *LicenseService) DeleteLicense(ctx context.Context, id uint) error {
	return changeLicenseSeats(ctx, id, licenseSeats(id), func(tx *gorm.DB) error {
		var before model.License
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "product_id", "status", "expired_at", "current_node_count").First(&before, id).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("license not found")
		}
		if err != nil {
			return WrapInternal("get license failed", err)
		}
		if err := archiveLicenseRows(tx, []uint{id}); err != nil {
			return WrapInternal("archive license failed", err)
		}
		return recordAuditLog(ctx, tx, "license", id, "delete", map[string]any{
			"product_id": before.ProductID, "previous_status": ToEntityLicense(&before).CalculateStatus(time.Now()),
			"previous_node_count": before.CurrentNodeCount, "expired_at": before.ExpiredAt,
		})
	})
}

// GetLicenseDataByID 根据ID获取许可证
func (s *LicenseService) GetLicenseDataByID(ctx context.Context, id uint) (*LicenseData, error) {
	license, err := GetLicenseEntityByID(ctx, global.DB.WithContext(ctx), id)
	if err != nil {
		return nil, err
	}
	if license == nil {
		return nil, ErrNotFound("license not found")
	}
	return toLicenseData(license), nil
}

// GetLicenseDataByKey 根据许可证密钥获取许可证
func (s *LicenseService) GetLicenseDataByKey(ctx context.Context, key string) (*LicenseData, error) {
	license, err := GetLicenseEntityByKey(ctx, global.DB.WithContext(ctx), key)
	if err != nil {
		return nil, err
	}
	if license == nil {
		return nil, ErrNotFound("license not found")
	}
	return toLicenseData(license), nil
}

func (s *LicenseService) ListLicenses(ctx context.Context, cmd ListLicensesCommand) ([]LicenseData, error) {
	return listLicensesAt(ctx, cmd, time.Now())
}

// 过滤与响应复用同一时间快照，避免在遍历结果时跨越到期点。
func listLicensesAt(ctx context.Context, cmd ListLicensesCommand, now time.Time) ([]LicenseData, error) {
	query := global.DB.WithContext(ctx).Model(&model.License{}).Order("id DESC")
	if cmd.ProductID != nil {
		query = query.Where("product_id = ?", *cmd.ProductID)
	}
	if cmd.LicenseKeySuffix != nil {
		if !licenseSuffixPattern.MatchString(*cmd.LicenseKeySuffix) {
			return nil, ErrBadRequest("license_key_suffix must contain 1 to 4 alphanumeric characters")
		}
		query = query.Where("license_key LIKE ?", "%"+*cmd.LicenseKeySuffix)
	}
	licenses, err := findLicensesAt(query, now, cmd.Status, cmd.Offset, cmd.Limit)
	if err != nil {
		return nil, WrapInternal("list licenses failed", err)
	}

	data := make([]LicenseData, 0, len(licenses))
	for i := range licenses {
		license := ToEntityLicense(&licenses[i])
		license.Status = license.CalculateStatus(now)
		data = append(data, *toLicenseData(license))
	}
	return data, nil
}

// findLicensesAt mirrors License.CalculateStatus. Inactive and revoked are
// authoritative. For both other stored states expiry alone decides membership.
func findLicensesAt(query *gorm.DB, now time.Time, status *int, offset, limit int) ([]model.License, error) {
	if status != nil {
		target := entity.LicenseStatus(*status)
		switch target {
		case entity.StatusActive, entity.StatusExpired:
			query = query.Where("status IN ?", []int{int(entity.StatusActive), int(entity.StatusExpired)})
			if query.Dialector.Name() == "sqlite" {
				return sqliteLicensesAt(query, now, target, offset, limit)
			}
			if target == entity.StatusExpired {
				query = query.Where("expired_at < ?", now)
			} else {
				query = query.Where("expired_at IS NULL OR expired_at >= ?", now)
			}
		default:
			query = query.Where("status = ?", *status)
		}
	}
	if limit > 0 {
		query = query.Limit(limit)
	}
	if offset > 0 {
		query = query.Offset(offset)
	}
	var licenses []model.License
	err := query.Find(&licenses).Error
	return licenses, err
}

// SQLite stores timestamps as text with offsets. Lexical comparison can
// misorder instants and SQLite date functions lose sub-millisecond precision.
// Stream candidates through the same driver decoder used by detail reads.
// Count only matching rows toward the page and stop once the page is full.
func sqliteLicensesAt(query *gorm.DB, now time.Time, target entity.LicenseStatus, offset, limit int) ([]model.License, error) {
	rows, err := query.Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var licenses []model.License
	for rows.Next() {
		var row model.License
		if err := query.ScanRows(rows, &row); err != nil {
			return nil, err
		}
		if ToEntityLicense(&row).CalculateStatus(now) != target {
			continue
		}
		if offset > 0 {
			offset--
			continue
		}
		licenses = append(licenses, row)
		if limit > 0 && len(licenses) == limit {
			break
		}
	}
	return licenses, rows.Err()
}

// 客户端自行解释功能标识。不能静默修剪、截断或替换无效字符。
func validateFeatureMask(mask string) error {
	if utf8.RuneCountInString(mask) > 255 || strings.TrimSpace(mask) != mask ||
		strings.ContainsRune(mask, utf8.RuneError) || strings.IndexFunc(mask, unicode.IsControl) >= 0 {
		return ErrBadRequest("feature_mask must contain at most 255 characters without surrounding whitespace, control or replacement characters")
	}
	return nil
}

func validateCreateLicenseCommand(cmd CreateLicenseCommand) error {
	if cmd.ProductID == 0 {
		return ErrBadRequest("product_id is required")
	}
	if cmd.ValidityHours <= 0 {
		return ErrBadRequest("validity_hours must be greater than 0")
	}
	if cmd.MaxNodes < 0 {
		return ErrBadRequest("max_nodes must be greater than or equal to 0")
	}
	if cmd.MaxConcurrent < 0 {
		return ErrBadRequest("max_concurrent must be greater than or equal to 0")
	}
	return validateFeatureMask(cmd.FeatureMask)
}

func validateBatchCreateLicenseCommand(cmd BatchCreateLicenseCommand) error {
	if err := validateCreateLicenseCommand(CreateLicenseCommand{
		ProductID:     cmd.ProductID,
		ValidityHours: cmd.ValidityHours,
		MaxNodes:      cmd.MaxNodes,
		MaxConcurrent: cmd.MaxConcurrent,
		FeatureMask:   cmd.FeatureMask,
		Remark:        cmd.Remark,
	}); err != nil {
		return err
	}
	if cmd.Count <= 0 {
		return ErrBadRequest("count must be greater than 0")
	}
	if cmd.Count > 1000 {
		return ErrBadRequest("count must be less than or equal to 1000")
	}
	return nil
}

var licenseSuffixPattern = regexp.MustCompile("^[a-zA-Z0-9]{1,4}$")

func licenseKeyHint(key string) string {
	const mask = "****"
	// Older installations may have short or non-ASCII keys.
	chars := []rune(key)
	if len(chars) <= 8 {
		return mask
	}
	return mask + string(chars[len(chars)-4:])
}

func toIssuedLicenseData(license *model.License) *IssuedLicenseData {
	return &IssuedLicenseData{
		LicenseData: *toLicenseData(ToEntityLicense(license)),
		LicenseKey:  license.LicenseKey,
	}
}

func toLicenseData(license *entity.License) *LicenseData {
	return &LicenseData{
		ID:               license.ID,
		ProductID:        license.ProductID,
		LicenseKeyHint:   licenseKeyHint(license.LicenseKey),
		ValidityHours:    license.ValidityHours,
		ActivatedAt:      license.ActivatedAt,
		ExpiredAt:        license.ExpiredAt,
		CurrentNodeCount: license.CurrentNodeCount,
		Status:           int(license.Status),
		Remark:           license.Remark,
		MaxNodes:         license.MaxNodes,
		MaxConcurrent:    license.MaxConcurrent,
		FeatureMask:      license.FeatureMask,
	}
}
