package repository

import (
	"context"

	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

type ProductVersionRepository struct {
}

func NewProductVersionRepository() *ProductVersionRepository {
	return &ProductVersionRepository{}
}

func (r *ProductVersionRepository) Create(ctx context.Context, db *gorm.DB, productVersion *model.ProductVersion) error {
	return Use(db.WithContext(ctx)).CreateProductVersion(productVersion)
}

func (r *ProductVersionRepository) GetByID(ctx context.Context,
	db *gorm.DB, id uint) (*model.ProductVersion, error) {
	return optional(firstByID[model.ProductVersion](db.WithContext(ctx), id))
}

func (r *ProductVersionRepository) ListByProductID(ctx context.Context,
	db *gorm.DB, productID uint) ([]model.ProductVersion, error) {
	return Use(db.WithContext(ctx)).ProductVersions(productID)
}

func (r *ProductVersionRepository) Update(ctx context.Context,
	db *gorm.DB, id uint, vars map[string]any) error {
	return db.WithContext(ctx).Model(&model.ProductVersion{}).Where("id = ?", id).Updates(vars).Error
}
