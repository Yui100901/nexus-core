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

	"nexus-core/domain/entity"

	"github.com/google/uuid"
	"gorm.io/gorm"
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
		FeatureMask:   "",
		Remark:        cmd.Remark,
	}
	err := licenseRepo.Create(ctx, global.DB.WithContext(ctx), license)
	if err != nil {
		return nil, WrapInternal("create license failed", err)
	}
	recordAuditLog(ctx, global.DB.WithContext(ctx), "license", license.ID, "create", map[string]interface{}{
		"product_id": license.ProductID,
	})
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
			FeatureMask:   "",
			Remark:        cmd.Remark,
		})
	}

	if err := global.DB.WithContext(ctx).Create(&licenses).Error; err != nil {
		return nil, WrapInternal("batch create licenses failed", err)
	}

	data := make([]IssuedLicenseData, 0, len(licenses))
	for i := range licenses {
		recordAuditLog(ctx, global.DB.WithContext(ctx), "license", licenses[i].ID, "create", map[string]interface{}{
			"product_id":   licenses[i].ProductID,
			"batch_create": true,
		})
		data = append(data, *toIssuedLicenseData(&licenses[i]))
	}
	return data, nil
}

// RevokeLicense 吊销与审计同事务提交，保留任何已经提交的时长变更。
func (s *LicenseService) RevokeLicense(ctx context.Context, licenseID uint) error {
	return releaseAfterCommit(ctx, licenseSeats(licenseID), func(tx *gorm.DB) error {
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

// UpdateLicense 更新许可证信息
func (s *LicenseService) UpdateLicense(ctx context.Context, cmd UpdateLicenseCommand) error {
	id := cmd.ID
	if id == 0 {
		return ErrBadRequest("id is required")
	}
	if cmd.MaxNodes < 0 {
		return ErrBadRequest("max_nodes must be greater than or equal to 0")
	}
	if cmd.MaxConcurrent < 0 {
		return ErrBadRequest("max_concurrent must be greater than or equal to 0")
	}
	updates := map[string]interface{}{
		"max_nodes":      cmd.MaxNodes,
		"max_concurrent": cmd.MaxConcurrent,
		"feature_mask":   cmd.FeatureMask,
		"remark":         cmd.Remark,
	}
	result := global.DB.WithContext(ctx).Model(&model.License{}).Where("id = ?", id).Updates(updates)
	if result.Error != nil {
		return WrapInternal("update license failed", result.Error)
	}
	if result.RowsAffected == 0 {
		return ErrNotFound("license not found")
	}
	recordAuditLog(ctx, global.DB.WithContext(ctx), "license", id, "update", map[string]interface{}{
		"max_nodes":      cmd.MaxNodes,
		"max_concurrent": cmd.MaxConcurrent,
		"feature_mask":   cmd.FeatureMask,
	})
	return nil
}

// RemoveBindings 移除许可证的所有绑定关系
func (s *LicenseService) RemoveBindings(ctx context.Context, id uint) error {
	return releaseAfterCommit(ctx, licenseSeats(id), func(tx *gorm.DB) error {
		var license model.License
		err := tx.Where("id = ?", id).First(&license).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("license not found")
		}
		if err != nil {
			return WrapInternal("get license failed", err)
		}
		if err := tx.Where("license_id = ?", id).Delete(&model.NodeLicenseBinding{}).Error; err != nil {
			return WrapInternal("remove license bindings failed", err)
		}
		if err := resetLicenseNodeCount(ctx, tx, id); err != nil {
			return WrapInternal("reset license node count failed", err)
		}
		recordAuditLog(ctx, tx, "license", id, "remove_bindings", nil)
		return nil
	})
}

// DeleteLicense 删除许可证
func (s *LicenseService) DeleteLicense(ctx context.Context, id uint) error {
	return releaseAfterCommit(ctx, licenseSeats(id), func(tx *gorm.DB) error {
		if err := tx.Where("license_id = ?", id).Delete(&model.NodeLicenseBinding{}).Error; err != nil {
			return WrapInternal("delete license bindings failed", err)
		}
		if err := tx.Where("license_id = ?", id).Delete(&model.LicenseProductScope{}).Error; err != nil {
			return WrapInternal("delete license product scopes failed", err)
		}
		if err := tx.Where("license_id = ?", id).Delete(&model.LicenseServiceScope{}).Error; err != nil {
			return WrapInternal("delete license service scopes failed", err)
		}
		result := tx.Where("id = ?", id).Delete(&model.License{})
		if result.Error != nil {
			return WrapInternal("delete license failed", result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrNotFound("license not found")
		}
		recordAuditLog(ctx, tx, "license", id, "delete", nil)
		return nil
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
	query := global.DB.WithContext(ctx).Model(&model.License{}).Order("id DESC")
	if cmd.ProductID != nil {
		query = query.Where("product_id = ?", *cmd.ProductID)
	}
	if cmd.Status != nil {
		query = query.Where("status = ?", *cmd.Status)
	}
	if cmd.LicenseKeySuffix != nil {
		if !licenseSuffixPattern.MatchString(*cmd.LicenseKeySuffix) {
			return nil, ErrBadRequest("license_key_suffix must contain 1 to 4 alphanumeric characters")
		}
		query = query.Where("license_key LIKE ?", "%"+*cmd.LicenseKeySuffix)
	}
	if cmd.Limit > 0 {
		query = query.Limit(cmd.Limit)
	}
	if cmd.Offset > 0 {
		query = query.Offset(cmd.Offset)
	}

	var licenses []model.License
	if err := query.Find(&licenses).Error; err != nil {
		return nil, WrapInternal("list licenses failed", err)
	}

	data := make([]LicenseData, 0, len(licenses))
	for i := range licenses {
		entityLicense := ToEntityLicense(&licenses[i])
		entityLicense.Status = entityLicense.CalculateStatus(time.Now())
		data = append(data, *toLicenseData(entityLicense))
	}
	return data, nil
}

// CleanInvalidLicense 删除所有过期的许可证，同时删除节点许可证绑定
func (s *LicenseService) CleanInvalidLicense(ctx context.Context) error {
	removed := make(map[uint]bool)
	match := func(key *monitor.OnlineNodeKey) bool { return removed[key.LicenseID] }
	return releaseAfterCommit(ctx, match, func(tx *gorm.DB) error {
		var expiredLicenses []model.License

		// 查询所有已过期或被吊销的许可证
		if err := tx.Where("(expired_at IS NOT NULL AND expired_at < ?) OR status IN (?, ?)",
			time.Now(), entity.StatusExpired, entity.StatusRevoked).
			Find(&expiredLicenses).Error; err != nil {
			return err
		}

		if len(expiredLicenses) == 0 {
			return nil // 没有无效的许可证
		}

		// 提取所有无效许可证的 ID
		var ids []uint
		for _, lic := range expiredLicenses {
			ids = append(ids, lic.ID)
			removed[lic.ID] = true
		}

		// 删除节点绑定关系
		if err := tx.Where("license_id IN ?", ids).Delete(&model.NodeLicenseBinding{}).Error; err != nil {
			return err
		}
		if err := tx.Where("license_id IN ?", ids).Delete(&model.LicenseProductScope{}).Error; err != nil {
			return err
		}
		if err := tx.Where("license_id IN ?", ids).Delete(&model.LicenseServiceScope{}).Error; err != nil {
			return err
		}

		// 删除许可证
		if err := tx.Where("id IN ?", ids).Delete(&model.License{}).Error; err != nil {
			return err
		}

		for _, id := range ids {
			recordAuditLog(ctx, tx, "license", id, "clean_invalid", nil)
		}
		return nil
	})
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
	return nil
}

func validateBatchCreateLicenseCommand(cmd BatchCreateLicenseCommand) error {
	if err := validateCreateLicenseCommand(CreateLicenseCommand{
		ProductID:     cmd.ProductID,
		ValidityHours: cmd.ValidityHours,
		MaxNodes:      cmd.MaxNodes,
		MaxConcurrent: cmd.MaxConcurrent,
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
		ID:             license.ID,
		ProductID:      license.ProductID,
		LicenseKeyHint: licenseKeyHint(license.LicenseKey),
		ValidityHours:  license.ValidityHours,
		Status:         int(license.Status),
		Remark:         license.Remark,
		MaxNodes:       license.MaxNodes,
		MaxConcurrent:  license.MaxConcurrent,
		FeatureMask:    license.FeatureMask,
	}
}
