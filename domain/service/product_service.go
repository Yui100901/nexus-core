package service

import (
	"context"
	"errors"
	"strings"

	"nexus-core/domain/entity"
	"nexus-core/monitor"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ProductService 提供产品相关的业务逻辑服务
// 管理产品的创建、查询、版本控制等操作
type ProductService struct {
	rt *Runtime
}

// Products 管理产品、版本和定时发布。
func (r *Runtime) Products() *ProductService {
	return &ProductService{rt: r}
}

// Deprecated: use Runtime.Products to bind a specific application instance.
func NewProductService() *ProductService {
	return (*Runtime)(nil).Products()
}

// CreateProduct 创建新产品
// 包括产品基本信息和版本列表的持久化存储
func (s *ProductService) CreateProduct(ctx context.Context, cmd CreateProductCommand) (*ProductData, error) {
	pProduct := &model.Product{
		Name:        cmd.Name,
		Description: cmd.Description,
	}
	if err := s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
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
	pProduct, err := productRepo.GetByID(ctx, s.rt.db().WithContext(ctx), id)
	if err != nil {
		return nil, err
	}
	if pProduct == nil {
		return nil, ErrNotFound("product not found")
	}
	return s.productDataFromModel(ctx, s.rt.db().WithContext(ctx), pProduct)
}

func (s *ProductService) ListProducts(ctx context.Context, cmd ListProductsCommand) ([]ProductData, error) {
	query := s.rt.db().WithContext(ctx).Model(&model.Product{}).Order("id DESC")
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
		if err := s.rt.db().WithContext(ctx).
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
				if err := s.rt.invalidateBindingAccess(tx.Where("product_id = ?", cmd.ID)); err != nil {
					return err
				}
			}
		}
		return recordAuditLog(ctx, tx, "product", cmd.ID, "update", audit)
	}
	var err error
	if cmd.Status != nil && entity.ProductStatus(*cmd.Status) != entity.ProductStatusEnabled {
		err = s.rt.releaseAfterCommit(ctx, func(key *monitor.OnlineNodeKey) bool { return key.ProductID == cmd.ID }, change)
	} else {
		err = s.rt.db().WithContext(ctx).Transaction(change)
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
	return s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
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
	return s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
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
