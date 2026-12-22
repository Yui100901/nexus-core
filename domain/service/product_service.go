package service

import (
	"context"
	"strings"

	"nexus-core/domain/entity"
	"nexus-core/monitor"
	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"

	"gorm.io/gorm"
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
		if err := repository.Use(tx).CreateProduct(pProduct); err != nil {
			return err
		}
		return recordAuditLog(ctx, tx, "product", pProduct.ID, "create", map[string]any{"status": pProduct.Status})
	}); err != nil {
		return nil, err
	}
	data := toProductData(pProduct, []ProductVersionData{})
	return &data, nil
}

// GetProductDataByID 根据ID获取产品信息
func (s *ProductService) GetProductDataByID(ctx context.Context, id uint) (*ProductData, error) {
	store := repository.Use(s.rt.db().WithContext(ctx))
	product, err := store.ProductByID(id)
	if repository.IsNotFound(err) {
		return nil, ErrNotFound("product not found")
	}
	if err != nil {
		return nil, err
	}
	versions, err := store.ProductVersionsByProducts([]uint{id})
	if err != nil {
		return nil, WrapInternal("list product versions failed", err)
	}
	data := toProductData(product, make([]ProductVersionData, 0, len(versions)))
	for i := range versions {
		data.Versions = append(data.Versions, *toProductVersionData(&versions[i]))
	}
	return &data, nil
}

func (s *ProductService) ListProducts(ctx context.Context, cmd ListProductsCommand) ([]ProductData, error) {
	store := repository.Use(s.rt.db().WithContext(ctx))
	products, err := store.ListProducts(repository.ProductFilter{
		Name: cmd.Name, Status: cmd.Status, Page: repository.Page{Limit: cmd.Limit, Offset: cmd.Offset},
	})
	if err != nil {
		return nil, WrapInternal("list products failed", err)
	}
	ids := make([]uint, len(products))
	for i := range products {
		ids[i] = products[i].ID
	}
	versions, err := store.ProductVersionsByProducts(ids)
	if err != nil {
		return nil, WrapInternal("list product versions failed", err)
	}
	byProduct := make(map[uint][]ProductVersionData, len(products))
	for i := range versions {
		id := versions[i].ProductID
		byProduct[id] = append(byProduct[id], *toProductVersionData(&versions[i]))
	}
	data := make([]ProductData, 0, len(products))
	for i := range products {
		data = append(data, toProductData(&products[i], byProduct[products[i].ID]))
	}
	return data, nil
}

// Reject unknown legacy values as well as both explicit suspension states.
func requireEnabledProduct(status entity.ProductStatus) error {
	if status.Enabled() {
		return nil
	}
	switch status {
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

	patch := entity.ProductPatch{Description: cmd.Description}
	if cmd.Name != nil {
		name := strings.TrimSpace(*cmd.Name)
		patch.Name = &name
	}
	if cmd.Status != nil {
		status := entity.ProductStatus(*cmd.Status)
		patch.Status = &status
	}
	if err := patch.Validate(); err != nil {
		return nil, ErrBadRequest(err.Error())
	}

	change := func(tx *gorm.DB) error {
		store := repository.Use(tx)
		previous, err := store.ProductStatusForUpdate(cmd.ID)
		if repository.IsNotFound(err) {
			return ErrNotFound("product not found")
		}
		if err != nil {
			return WrapInternal("get product failed", err)
		}
		if err := store.UpdateProduct(cmd.ID, patch); err != nil {
			return WrapInternal("update product failed", err)
		}
		audit := map[string]any{"name_changed": cmd.Name != nil, "description_changed": cmd.Description != nil}
		if cmd.Status != nil {
			audit["previous_status"] = previous
			audit["status"] = *cmd.Status
		}
		if patch.SuspendsAccess() {
			if err := s.rt.invalidateBindingAccess(tx, repository.ProductBindings(cmd.ID)); err != nil {
				return err
			}
		}
		return recordAuditLog(ctx, tx, "product", cmd.ID, "update", audit)
	}
	var err error
	if patch.SuspendsAccess() {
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
		store := repository.Use(tx)
		version, err := store.ProductVersionForUpdate(cmd.VersionID)
		if repository.IsNotFound(err) {
			return ErrNotFound("version not found")
		}
		if err != nil {
			return WrapInternal("get version failed", err)
		}
		if version.ProductID != cmd.ProductID {
			return ErrBadRequest("version does not belong to product")
		}
		if !ToEntityVersion(version).IsAvailable() {
			return ErrConflict("min supported version must be available")
		}
		product, err := store.ProductForUpdate(cmd.ProductID)
		if repository.IsNotFound(err) {
			return ErrNotFound("product not found")
		}
		if err != nil {
			return WrapInternal("get product failed", err)
		}
		if err := store.SetProductMinimum(product.ID, cmd.VersionID); err != nil {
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
		store := repository.Use(tx)
		product, err := store.ProductByID(id)
		if repository.IsNotFound(err) {
			return ErrNotFound("product not found")
		}
		if err != nil {
			return WrapInternal("get product failed", err)
		}

		licenseCount, err := store.CountProductLicenses(id)
		if err != nil {
			return WrapInternal("count product licenses failed", err)
		}
		if licenseCount > 0 {
			return ErrConflict("product has licenses")
		}

		controlServiceCount, err := store.CountProductControlServices(id)
		if err != nil {
			return WrapInternal("count product control services failed", err)
		}
		if controlServiceCount > 0 {
			return ErrConflict("product has control services")
		}

		if err := store.DeleteProductVersions(id); err != nil {
			return WrapInternal("delete product versions failed", err)
		}
		if err := store.DeleteProduct(product); err != nil {
			return WrapInternal("delete product failed", err)
		}
		return recordAuditLog(ctx, tx, "product", id, "delete", map[string]any{"previous_status": product.Status})
	})
}

func toProductData(product *model.Product, versions []ProductVersionData) ProductData {
	return ProductData{
		ID:                    product.ID,
		Name:                  product.Name,
		Description:           product.Description,
		Status:                product.Status,
		MinSupportedVersionID: product.MinSupportedVersionID,
		Versions:              versions,
	}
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
