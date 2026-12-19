package service

import (
	"context"
	"errors"
	"fmt"
	"nexus-core/domain/entity"
	"nexus-core/global"
	"nexus-core/monitor"
	"nexus-core/persistence/model"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ProductService 提供产品相关的业务逻辑服务
// 管理产品的创建、查询、版本控制等操作
type ProductService struct {
}

// NewProductService 创建新的产品服务实例
func NewProductService() *ProductService {
	return &ProductService{}
}

// CreateProduct 创建新产品
// 包括产品基本信息和版本列表的持久化存储
func (s *ProductService) CreateProduct(ctx context.Context, cmd CreateProductCommand) (*ProductData, error) {
	pProduct := &model.Product{
		Name:        cmd.Name,
		Description: cmd.Description,
	}
	if err := global.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := productRepo.Create(ctx, tx, pProduct); err != nil {
			return err
		}
		return recordAuditLog(ctx, tx, "product", pProduct.ID, "create", map[string]any{"status": pProduct.Status})
	}); err != nil {
		return nil, err
	}
	return &ProductData{
		ID:                    pProduct.ID,
		Name:                  pProduct.Name,
		Description:           pProduct.Description,
		Status:                pProduct.Status,
		MinSupportedVersionID: pProduct.MinSupportedVersionID,
		Versions:              []ProductVersionData{},
	}, nil
}

// GetProductDataByID 根据ID获取产品信息
func (s *ProductService) GetProductDataByID(ctx context.Context, id uint) (*ProductData, error) {
	pProduct, err := productRepo.GetByID(ctx, global.DB.WithContext(ctx), id)
	if err != nil {
		return nil, err
	}
	if pProduct == nil {
		return nil, ErrNotFound("product not found")
	}
	return s.productDataFromModel(ctx, global.DB.WithContext(ctx), pProduct)
}

func (s *ProductService) ListProducts(ctx context.Context, cmd ListProductsCommand) ([]ProductData, error) {
	query := global.DB.WithContext(ctx).Model(&model.Product{}).Order("id DESC")
	if cmd.Name != nil && strings.TrimSpace(*cmd.Name) != "" {
		query = query.Where("name LIKE ?", "%"+strings.TrimSpace(*cmd.Name)+"%")
	}
	if cmd.Status != nil {
		query = query.Where("status = ?", *cmd.Status)
	}
	if cmd.Limit > 0 {
		query = query.Limit(cmd.Limit)
	}
	if cmd.Offset > 0 {
		query = query.Offset(cmd.Offset)
	}

	var products []model.Product
	if err := query.Find(&products).Error; err != nil {
		return nil, WrapInternal("list products failed", err)
	}

	productIDs := make([]uint, 0, len(products))
	for i := range products {
		productIDs = append(productIDs, products[i].ID)
	}

	versionsByProduct := map[uint][]ProductVersionData{}
	if len(productIDs) > 0 {
		var versions []model.ProductVersion
		if err := global.DB.WithContext(ctx).
			Where("product_id IN ?", productIDs).
			Order("product_id ASC, release_date ASC, id ASC").
			Find(&versions).Error; err != nil {
			return nil, WrapInternal("list product versions failed", err)
		}
		for i := range versions {
			item := toProductVersionData(&versions[i])
			versionsByProduct[versions[i].ProductID] = append(versionsByProduct[versions[i].ProductID], *item)
		}
	}

	data := make([]ProductData, 0, len(products))
	for i := range products {
		data = append(data, ProductData{
			ID:                    products[i].ID,
			Name:                  products[i].Name,
			Description:           products[i].Description,
			Status:                products[i].Status,
			MinSupportedVersionID: products[i].MinSupportedVersionID,
			Versions:              versionsByProduct[products[i].ID],
		})
	}
	return data, nil
}

// Reject unknown legacy values as well as both explicit suspension states.
func requireEnabledProduct(status entity.ProductStatus) error {
	switch status {
	case entity.ProductStatusEnabled:
		return nil
	case entity.ProductStatusDisabled:
		return accessDenied(ErrorKindForbidden, "product_disabled", "product disabled")
	case entity.ProductStatusDeprecated:
		return accessDenied(ErrorKindForbidden, "product_deprecated", "product deprecated")
	default:
		return accessDenied(ErrorKindForbidden, "product_unavailable", "product unavailable")
	}
}

func (s *ProductService) UpdateProduct(ctx context.Context, cmd UpdateProductCommand) (*ProductData, error) {
	if cmd.ID == 0 {
		return nil, ErrBadRequest("id is required")
	}

	updates := map[string]interface{}{}
	if cmd.Name != nil {
		name := strings.TrimSpace(*cmd.Name)
		if name == "" {
			return nil, ErrBadRequest("name is required")
		}
		updates["name"] = name
	}
	if cmd.Description != nil {
		updates["description"] = cmd.Description
	}
	if cmd.Status != nil {
		switch entity.ProductStatus(*cmd.Status) {
		case entity.ProductStatusEnabled, entity.ProductStatusDisabled, entity.ProductStatusDeprecated:
			updates["status"] = *cmd.Status
		default:
			return nil, ErrBadRequest("product status must be 1, 2 or 3")
		}
	}
	if len(updates) == 0 {
		return nil, ErrBadRequest("no product fields to update")
	}

	change := func(tx *gorm.DB) error {
		var before model.Product
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "status").Where("id = ?", cmd.ID).First(&before).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("product not found")
		}
		if err != nil {
			return WrapInternal("get product failed", err)
		}
		if err := tx.Model(&model.Product{}).Where("id = ?", cmd.ID).Updates(updates).Error; err != nil {
			return WrapInternal("update product failed", err)
		}
		audit := map[string]any{"name_changed": cmd.Name != nil, "description_changed": cmd.Description != nil}
		if cmd.Status != nil {
			audit["previous_status"] = before.Status
			audit["status"] = *cmd.Status
			if entity.ProductStatus(*cmd.Status) != entity.ProductStatusEnabled {
				if err := invalidateBindingAccess(tx.Where("product_id = ?", cmd.ID)); err != nil {
					return err
				}
			}
		}
		return recordAuditLog(ctx, tx, "product", cmd.ID, "update", audit)
	}
	var err error
	if cmd.Status != nil && entity.ProductStatus(*cmd.Status) != entity.ProductStatusEnabled {
		err = releaseAfterCommit(ctx, func(key *monitor.OnlineNodeKey) bool { return key.ProductID == cmd.ID }, change)
	} else {
		err = global.DB.WithContext(ctx).Transaction(change)
	}
	if err != nil {
		return nil, err
	}
	return s.GetProductDataByID(ctx, cmd.ID)
}

// SetMinSupportedVersion 设置产品的最低支持版本
// 用于控制产品版本的兼容性要求
func (s *ProductService) SetMinSupportedVersion(ctx context.Context, cmd UpdateMinVersionCommand) error {
	if cmd.ProductID == 0 || cmd.VersionID == 0 {
		return ErrBadRequest("product_id and version_id are required")
	}
	return global.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var version model.ProductVersion
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&version, cmd.VersionID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("version not found")
		}
		if err != nil {
			return WrapInternal("get version failed", err)
		}
		if version.ProductID != cmd.ProductID {
			return ErrBadRequest("version does not belong to product")
		}
		if version.Status != int(entity.VersionStatusAvailable) || version.ReleaseDate == nil {
			return ErrConflict("min supported version must be available")
		}
		var product model.Product
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&product, cmd.ProductID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("product not found")
		}
		if err != nil {
			return WrapInternal("get product failed", err)
		}
		if err := tx.Model(&model.Product{}).Where("id = ?", product.ID).Update("min_supported_version_id", cmd.VersionID).Error; err != nil {
			return WrapInternal("update min supported version failed", err)
		}
		return recordAuditLog(ctx, tx, "product", cmd.ProductID, "set_min_version", map[string]any{
			"previous_version_id": product.MinSupportedVersionID, "version_id": cmd.VersionID,
		})
	})
}

// DeleteProduct 删除产品
// 若产品仍有关联 License 或控制服务定义，则阻断删除，避免破坏授权和控制链路。
func (s *ProductService) DeleteProduct(ctx context.Context, id uint) error {
	return global.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var product model.Product
		err := tx.Where("id = ?", id).First(&product).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("product not found")
		}
		if err != nil {
			return WrapInternal("get product failed", err)
		}

		var licenseCount int64
		if err := tx.Model(&model.License{}).Where("product_id = ?", id).Count(&licenseCount).Error; err != nil {
			return WrapInternal("count product licenses failed", err)
		}
		if licenseCount > 0 {
			return ErrConflict("product has licenses")
		}

		var controlServiceCount int64
		if err := tx.Model(&model.ControlService{}).Where("product_id = ?", id).Count(&controlServiceCount).Error; err != nil {
			return WrapInternal("count product control services failed", err)
		}
		if controlServiceCount > 0 {
			return ErrConflict("product has control services")
		}

		if err := tx.Where("product_id = ?", id).Delete(&model.ProductVersion{}).Error; err != nil {
			return WrapInternal("delete product versions failed", err)
		}
		if err := tx.Delete(&product).Error; err != nil {
			return WrapInternal("delete product failed", err)
		}
		return recordAuditLog(ctx, tx, "product", id, "delete", map[string]any{"previous_status": product.Status})
	})
}

// Only scheduled drafts have a release date. An immediate release gets the
// server clock, and a held draft discards any stale value sent by a client.
func (s *ProductService) CreateProductVersion(ctx context.Context, cmd CreateProductVersionCommand) (*ProductVersionData, error) {
	version := &model.ProductVersion{
		ProductID:   cmd.ProductID,
		VersionCode: cmd.VersionCode,
		Description: cmd.Description,
		Status:      int(entity.VersionStatusUnreleased),
		IsEnabled:   true,
	}
	switch cmd.Method {
	case ReleaseScheduled:
		if cmd.ReleaseDate == nil || cmd.ReleaseDate.IsZero() {
			return nil, ErrBadRequest("release_date is required for scheduled release")
		}
		date := cmd.ReleaseDate.UTC()
		version.ReleaseDate = &date
	case ReleaseImmediate, ReleaseHold:
	default:
		return nil, ErrBadRequest("release_method must be 0, 1 or 2")
	}

	err := global.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		product, err := GetProductEntityByID(ctx, tx, cmd.ProductID)
		if err != nil {
			return err
		}
		if product == nil {
			return ErrNotFound("product not found")
		}
		if product.ExistsVersionCode(cmd.VersionCode) {
			return ErrConflict("version code already exists")
		}
		if err := productVersionRepo.Create(ctx, tx, version); err != nil {
			return err
		}

		now := time.Now().UTC()
		if cmd.Method == ReleaseImmediate {
			return publishVersion(ctx, tx, version, now, "release_version")
		}
		if cmd.Method == ReleaseScheduled && !version.ReleaseDate.After(now) {
			return publishVersion(ctx, tx, version, *version.ReleaseDate, "release_due_version")
		}
		return recordAuditLog(ctx, tx, "product", cmd.ProductID, "create_version", map[string]any{
			"version_id": version.ID, "release_method": cmd.Method, "release_date": version.ReleaseDate,
		})
	})
	if err != nil {
		return nil, err
	}
	return toProductVersionData(version), nil
}

// ReleaseVersion publishes now or explicitly schedules an unreleased draft.
func (s *ProductService) ReleaseVersion(ctx context.Context, cmd ReleaseNewVersionCommand) error {
	if cmd.ProductID == 0 || cmd.VersionID == 0 {
		return ErrBadRequest("product_id and version_id are required")
	}
	if cmd.ReleaseDate != nil && cmd.ReleaseDate.IsZero() {
		return ErrBadRequest("invalid release_date")
	}
	return global.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var v model.ProductVersion
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", cmd.VersionID).First(&v).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("version not found")
		}
		if err != nil {
			return WrapInternal("get version failed", err)
		}
		if v.ProductID != cmd.ProductID {
			return ErrBadRequest("version does not belong to product")
		}
		if v.Status != int(entity.VersionStatusUnreleased) {
			return ErrConflict("only unreleased versions can be published")
		}

		now := time.Now().UTC()
		if cmd.ReleaseDate == nil {
			return publishVersion(ctx, tx, &v, now, "release_version")
		}
		date := cmd.ReleaseDate.UTC()
		if !date.After(now) {
			return publishVersion(ctx, tx, &v, date, "release_version")
		}
		if err := tx.Model(&model.ProductVersion{}).
			Where("id = ? AND status = ?", v.ID, entity.VersionStatusUnreleased).
			Update("release_date", date).Error; err != nil {
			return WrapInternal("schedule version release failed", err)
		}
		return recordAuditLog(ctx, tx, "product", v.ProductID, "schedule_version_release", map[string]any{
			"version_id": v.ID, "release_date": date,
		})
	})
}

// The state transition, first minimum version and audit share one transaction.
func publishVersion(ctx context.Context, tx *gorm.DB, v *model.ProductVersion, date time.Time, action string) error {
	date = date.UTC()
	result := tx.Model(&model.ProductVersion{}).
		Where("id = ? AND product_id = ? AND status = ?", v.ID, v.ProductID, entity.VersionStatusUnreleased).
		Updates(map[string]any{"status": entity.VersionStatusAvailable, "release_date": date})
	if result.Error != nil {
		return WrapInternal("release version failed", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrConflict("version no longer unreleased")
	}
	if err := tx.Model(&model.Product{}).
		Where("id = ? AND min_supported_version_id IS NULL", v.ProductID).
		Update("min_supported_version_id", v.ID).Error; err != nil {
		return WrapInternal("update min supported version failed", err)
	}
	v.Status, v.ReleaseDate = int(entity.VersionStatusAvailable), &date
	return recordAuditLog(ctx, tx, "product", v.ProductID, action, map[string]any{
		"version_id": v.ID, "release_date": date,
	})
}

func (s *ProductService) ReleaseDueProductVersions(ctx context.Context) error {
	return s.releaseDueProductVersionsAt(ctx, time.Now().UTC())
}

func (s *ProductService) releaseDueProductVersionsAt(ctx context.Context, now time.Time) error {
	db := global.DB.WithContext(ctx)
	pending := db.Select("id", "release_date").
		Where("status = ? AND release_date IS NOT NULL", entity.VersionStatusUnreleased)
	// SQLite orders DATETIME text by wall clock, ignoring historical offsets.
	// Parse those rows before comparing instants and choosing the first minimum.
	if db.Dialector.Name() != "sqlite" {
		pending = pending.Where("release_date <= ?", now.UTC())
	}
	var versions []model.ProductVersion
	if err := pending.Find(&versions).Error; err != nil {
		return WrapInternal("list due product versions failed", err)
	}
	due := versions[:0]
	for _, v := range versions {
		if v.ReleaseDate != nil && !v.ReleaseDate.IsZero() && !v.ReleaseDate.After(now) {
			due = append(due, v)
		}
	}
	sort.Slice(due, func(i, j int) bool {
		a, b := due[i], due[j]
		if a.ReleaseDate.Equal(*b.ReleaseDate) {
			return a.ID < b.ID
		}
		return a.ReleaseDate.Before(*b.ReleaseDate)
	})
	for _, candidate := range due {
		if err := db.Transaction(func(tx *gorm.DB) error {
			// A different worker or administrator may have published, removed
			// or rescheduled this version since the initial scan.
			var v model.ProductVersion
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", candidate.ID).First(&v).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return WrapInternal("get scheduled version failed", err)
			}
			if v.Status != int(entity.VersionStatusUnreleased) || v.ReleaseDate == nil || !v.ReleaseDate.Equal(*candidate.ReleaseDate) {
				return nil
			}
			return publishVersion(ctx, tx, &v, *v.ReleaseDate, "release_due_version")
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *ProductService) StartScheduledReleaseWorker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		if err := s.ReleaseDueProductVersions(ctx); err != nil {
			fmt.Printf("release due product versions failed: %v\n", err)
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.ReleaseDueProductVersions(ctx); err != nil {
					fmt.Printf("release due product versions failed: %v\n", err)
				}
			}
		}
	}()
}

func (s *ProductService) DeprecateVersion(ctx context.Context, cmd DeprecateVersionCommand) error {
	if cmd.ProductID == 0 || cmd.VersionID == 0 {
		return ErrBadRequest("product_id and version_id are required")
	}
	return global.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var version model.ProductVersion
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND product_id = ?", cmd.VersionID, cmd.ProductID).First(&version).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("version not found")
		}
		if err != nil {
			return WrapInternal("get version failed", err)
		}
		var product model.Product
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&product, cmd.ProductID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("product not found")
		}
		if err != nil {
			return WrapInternal("get product failed", err)
		}
		if product.MinSupportedVersionID != nil && *product.MinSupportedVersionID == cmd.VersionID {
			return ErrConflict("min supported version cannot be deprecated")
		}
		if err := tx.Model(&model.ProductVersion{}).Where("id = ?", version.ID).Update("status", entity.VersionStatusDeprecated).Error; err != nil {
			return WrapInternal("deprecate version failed", err)
		}
		return recordAuditLog(ctx, tx, "product", cmd.ProductID, "deprecate_version", map[string]any{
			"version_id": cmd.VersionID, "previous_status": version.Status, "status": entity.VersionStatusDeprecated,
		})
	})
}

func (s *ProductService) DeleteProductVersion(ctx context.Context, cmd DeleteProductVersionCommand) error {
	if cmd.ProductID == 0 || cmd.VersionID == 0 {
		return ErrBadRequest("product_id and version_id are required")
	}

	return global.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var product model.Product
		err := tx.Where("id = ?", cmd.ProductID).First(&product).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("product not found")
		}
		if err != nil {
			return WrapInternal("get product failed", err)
		}
		if product.MinSupportedVersionID != nil && *product.MinSupportedVersionID == cmd.VersionID {
			return ErrConflict("min supported version cannot be deleted")
		}

		var version model.ProductVersion
		err = tx.Where("id = ? AND product_id = ?", cmd.VersionID, cmd.ProductID).First(&version).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("version not found")
		}
		if err != nil {
			return WrapInternal("get version failed", err)
		}

		if err := tx.Delete(&version).Error; err != nil {
			return WrapInternal("delete product version failed", err)
		}
		return recordAuditLog(ctx, tx, "product", cmd.ProductID, "delete_version", map[string]any{
			"version_id": cmd.VersionID, "previous_status": version.Status,
		})
	})
}

func (s *ProductService) productDataFromModel(ctx context.Context, db *gorm.DB, product *model.Product) (*ProductData, error) {
	var versions []model.ProductVersion
	if err := db.WithContext(ctx).
		Where("product_id = ?", product.ID).
		Order("release_date ASC, id ASC").
		Find(&versions).Error; err != nil {
		return nil, WrapInternal("list product versions failed", err)
	}

	data := &ProductData{
		ID:                    product.ID,
		Name:                  product.Name,
		Description:           product.Description,
		Status:                product.Status,
		MinSupportedVersionID: product.MinSupportedVersionID,
		Versions:              make([]ProductVersionData, 0, len(versions)),
	}
	for i := range versions {
		data.Versions = append(data.Versions, *toProductVersionData(&versions[i]))
	}
	return data, nil
}

func toProductVersionData(version *model.ProductVersion) *ProductVersionData {
	return &ProductVersionData{
		ID:          version.ID,
		ProductID:   version.ProductID,
		VersionCode: version.VersionCode,
		ReleaseDate: version.ReleaseDate,
		Description: version.Description,
		Status:      version.Status,
	}
}
