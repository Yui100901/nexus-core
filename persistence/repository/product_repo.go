package repository

import (
	"context"

	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

type ProductRepository struct {
}

func NewProductRepository() *ProductRepository {
	return &ProductRepository{}
}

func (r *ProductRepository) Create(ctx context.Context, db *gorm.DB, product *model.Product) error {
	return Use(db.WithContext(ctx)).CreateProduct(product)
}

// GetByID 根据 ID 获取产品及其版本
func (r *ProductRepository) GetByID(ctx context.Context, db *gorm.DB, id uint) (*model.Product, error) {
	return optional(Use(db.WithContext(ctx)).ProductByID(id))
}
