package service

import (
	"context"
	"regexp"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/repository"

	"gorm.io/gorm"
)

//
// @Author yfy2001
// @Date 2026/1/19 14 49
//

// LicenseService 提供许可证相关的业务逻辑服务
// 包括许可证的创建、更新、查询、激活和验证等功能
type LicenseService struct {
	rt *Runtime
}

// Licenses 管理许可证及其席位生命周期。
func (r *Runtime) Licenses() *LicenseService {
	return &LicenseService{rt: r}
}

// Deprecated: use Runtime.Licenses to bind a specific application instance.
func NewLicenseService() *LicenseService {
	return (*Runtime)(nil).Licenses()
}

func requireLicense(store repository.Store, id uint) error {
	err := store.RequireLicense(id)
	if repository.IsNotFound(err) {
		return ErrNotFound("license not found")
	}
	if err != nil {
		return WrapInternal("get license failed", err)
	}
	return nil
}

// ForceOfflineLicense blocks each bound device until its next successful
// registration. This includes key-only clients and sessions with no live seat.
func (s *LicenseService) ForceOfflineLicense(ctx context.Context, licenseID uint) error {
	if licenseID == 0 {
		return ErrBadRequest("id is required")
	}
	return s.rt.changeLicenseSeats(ctx, licenseID, licenseSeats(licenseID), func(tx *gorm.DB) error {
		store := repository.Use(tx)
		if err := requireLicense(store, licenseID); err != nil {
			return err
		}
		affected, err := store.ForceLicenseOffline(licenseID)
		if err != nil {
			return WrapInternal("force license offline failed", err)
		}
		if affected == 0 {
			return nil
		}
		return recordAuditLog(ctx, tx, "license", licenseID, "force_offline", map[string]any{"affected_bindings": affected})
	})
}

// RevokeLicense 吊销与审计同事务提交，保留任何已经提交的时长变更。
func (s *LicenseService) RevokeLicense(ctx context.Context, licenseID uint) error {
	return s.rt.changeLicenseSeats(ctx, licenseID, licenseSeats(licenseID), func(tx *gorm.DB) error {
		store := repository.Use(tx)
		changed, err := store.RevokeLicense(licenseID)
		if err != nil {
			return WrapInternal("revoke license failed", err)
		}
		if !changed {
			return requireLicense(store, licenseID)
		}
		if err := s.rt.invalidateBindingAccess(tx, repository.LicenseBindings(licenseID)); err != nil {
			return err
		}
		return recordAuditLog(ctx, tx, "license", licenseID, "revoke", nil)
	})
}

func (s *LicenseService) RestoreLicense(ctx context.Context, cmd RestoreLicenseCommand) (*LicenseData, error) {
	if cmd.ID == 0 {
		return nil, ErrBadRequest("id is required")
	}

	db := s.rt.db().WithContext(ctx)
	row, err := repository.Use(db).LicenseByID(cmd.ID)
	if repository.IsNotFound(err) {
		return nil, ErrNotFound("license not found")
	}
	if err != nil {
		return nil, WrapInternal("get license failed", err)
	}
	license := ToEntityLicense(row)
	if license.Status != entity.StatusRevoked {
		license.Status = license.CalculateStatus(time.Now())
		return toLicenseData(license), nil
	}

	unlock, err := s.rt.locks().LockLicense(ctx, cmd.ID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	license.Restore(time.Now())
	err = db.Transaction(func(tx *gorm.DB) error {
		changed, err := repository.Use(tx).RestoreLicense(license.ID, license.LifecycleVersion, license.Status)
		if err != nil {
			return WrapInternal("restore license failed", err)
		}
		if !changed {
			return ErrConflict("license changed during restore")
		}
		return recordAuditLog(ctx, tx, "license", license.ID, "restore", map[string]any{"status": license.Status})
	})
	if err != nil {
		return nil, err
	}
	return toLicenseData(license), nil
}

// licensePatchAudit is intentionally a whitelist. Notes stay out of the log.
func licensePatchAudit(p entity.LicensePatch) map[string]any {
	audit := make(map[string]any)
	if p.MaxNodes != nil {
		audit["max_nodes"] = *p.MaxNodes
	}
	if p.MaxConcurrent != nil {
		audit["max_concurrent"] = *p.MaxConcurrent
	}
	if p.FeatureMask != nil {
		audit["feature_mask"] = *p.FeatureMask
	}
	if p.ClearRemark || p.Remark != nil {
		audit["remark_changed"] = true
	}
	return audit
}

// UpdateLicense 只写入已提供的字段。校验失败时不执行任何 SQL。
func (s *LicenseService) UpdateLicense(ctx context.Context, cmd UpdateLicenseCommand) error {
	if cmd.ID == 0 {
		return ErrBadRequest("id is required")
	}
	patch := entity.LicensePatch{
		MaxNodes: cmd.MaxNodes, MaxConcurrent: cmd.MaxConcurrent, FeatureMask: cmd.FeatureMask,
		Remark: cmd.Remark, ClearRemark: cmd.ClearRemark,
	}
	if err := patch.Validate(); err != nil {
		return ErrBadRequest(err.Error())
	}
	// Serialize a new quota with the entire heartbeat, including the read of
	// the previous limit. Never change the local monitor before commit.
	limit := 0
	if cmd.MaxConcurrent != nil {
		limit = *cmd.MaxConcurrent
	}
	unlock, err := s.rt.locks().LockLicense(ctx, cmd.ID)
	if err != nil {
		return err
	}
	defer unlock()
	shared := s.rt.databaseSeatsEnabled()
	err = s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		store := repository.Use(tx)
		changed, err := store.PatchLicense(cmd.ID, patch)
		if err != nil {
			return WrapInternal("update license failed", err)
		}
		if !changed {
			return requireLicense(store, cmd.ID)
		}
		if shared && limit > 0 {
			if err := enforceSharedSeatLimit(tx, cmd.ID, limit); err != nil {
				return err
			}
		}
		return recordAuditLog(ctx, tx, "license", cmd.ID, "update", licensePatchAudit(patch))
	})
	if err == nil && !shared && limit > 0 {
		s.rt.monitor().EnforceLicenseLimit(cmd.ID, limit)
	}
	return err
}

// RemoveBindings 移除许可证的所有绑定关系
func (s *LicenseService) RemoveBindings(ctx context.Context, id uint) error {
	return s.rt.changeLicenseSeats(ctx, id, licenseSeats(id), func(tx *gorm.DB) error {
		store := repository.Use(tx)
		if err := requireLicense(store, id); err != nil {
			return err
		}
		if err := store.UnbindLicense(id, time.Now()); err != nil {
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
	return s.rt.changeLicenseSeats(ctx, id, licenseSeats(id), func(tx *gorm.DB) error {
		before, err := repository.Use(tx).LockLicenseForArchive(id)
		if repository.IsNotFound(err) {
			return ErrNotFound("license not found")
		}
		if err != nil {
			return WrapInternal("get license failed", err)
		}
		if err := archiveLicenseRows(tx, []uint{id}); err != nil {
			return WrapInternal("archive license failed", err)
		}
		return recordAuditLog(ctx, tx, "license", id, "delete", map[string]any{
			"product_id": before.ProductID, "previous_status": ToEntityLicense(before).CalculateStatus(time.Now()),
			"previous_node_count": before.CurrentNodeCount, "expired_at": before.ExpiredAt,
		})
	})
}

// GetLicenseDataByID 根据ID获取许可证
func (s *LicenseService) GetLicenseDataByID(ctx context.Context, id uint) (*LicenseData, error) {
	license, err := GetLicenseEntityByID(ctx, s.rt.db().WithContext(ctx), id)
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
	license, err := GetLicenseEntityByKey(ctx, s.rt.db().WithContext(ctx), key)
	if err != nil {
		return nil, err
	}
	if license == nil {
		return nil, ErrNotFound("license not found")
	}
	return toLicenseData(license), nil
}

func (s *LicenseService) ListLicenses(ctx context.Context, cmd ListLicensesCommand) ([]LicenseData, error) {
	return s.listLicensesAt(ctx, cmd, time.Now())
}

// 过滤与响应复用同一时间快照，避免在遍历结果时跨越到期点。
func (s *LicenseService) listLicensesAt(ctx context.Context, cmd ListLicensesCommand, now time.Time) ([]LicenseData, error) {
	if cmd.LicenseKeySuffix != nil && !licenseSuffixPattern.MatchString(*cmd.LicenseKeySuffix) {
		return nil, ErrBadRequest("license_key_suffix must contain 1 to 4 alphanumeric characters")
	}
	licenses, err := repository.Use(s.rt.db().WithContext(ctx)).LicensesAt(now, repository.LicenseFilter{
		ProductID: cmd.ProductID, KeySuffix: cmd.LicenseKeySuffix, Status: cmd.Status,
		Page: repository.Page{Offset: cmd.Offset, Limit: cmd.Limit},
	})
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

var licenseSuffixPattern = regexp.MustCompile("^[a-zA-Z0-9]{1,4}$")

func licenseKeyHint(key string) string {
	return repository.LicenseKeyHint(key)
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
