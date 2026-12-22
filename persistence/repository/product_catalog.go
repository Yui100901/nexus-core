package repository

import (
	"strings"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/gorm/clause"
)

func (s Store) CreateProduct(product *model.Product) error {
	return s.db.Create(product).Error
}

type ProductFilter struct {
	Name   *string
	Status *int
	Page
}

func (s Store) ListProducts(filter ProductFilter) ([]model.Product, error) {
	query := s.db.Model(&model.Product{}).Order("id DESC")
	if filter.Name != nil {
		if name := strings.TrimSpace(*filter.Name); name != "" {
			query = query.Where("name LIKE ?", "%"+name+"%")
		}
	}
	if filter.Status != nil {
		query = query.Where("status = ?", *filter.Status)
	}
	var rows []model.Product
	err := filter.Page.apply(query).Find(&rows).Error
	return rows, err
}

func (s Store) ProductForUpdate(id uint) (*model.Product, error) {
	return firstByID[model.Product](s.db.Clauses(clause.Locking{Strength: "UPDATE"}), id)
}

func (s Store) ProductStatusForUpdate(id uint) (int, error) {
	var row model.Product
	err := s.db.Clauses(clause.Locking{Strength: "UPDATE"}).
		Select("id", "status").Where("id = ?", id).First(&row).Error
	return row.Status, err
}

func (s Store) UpdateProduct(id uint, change entity.ProductPatch) error {
	fields := make(map[string]any, 3)
	if change.Name != nil {
		fields["name"] = *change.Name
	}
	if change.Description != nil {
		fields["description"] = *change.Description
	}
	if change.Status != nil {
		fields["status"] = *change.Status
	}
	return s.db.Model(&model.Product{}).Where("id = ?", id).Updates(fields).Error
}

func (s Store) SetProductMinimum(productID, versionID uint) error {
	return s.db.Model(&model.Product{}).Where("id = ?", productID).
		Update("min_supported_version_id", versionID).Error
}

func (s Store) InitializeProductMinimum(productID, versionID uint) error {
	return s.db.Model(&model.Product{}).
		Where("id = ? AND min_supported_version_id IS NULL", productID).
		Update("min_supported_version_id", versionID).Error
}

func (s Store) CountProductLicenses(productID uint) (int64, error) {
	var count int64
	err := s.db.Model(&model.License{}).Where("product_id = ?", productID).Count(&count).Error
	return count, err
}

func (s Store) CountProductControlServices(productID uint) (int64, error) {
	var count int64
	err := s.db.Model(&model.ControlService{}).Where("product_id = ?", productID).Count(&count).Error
	return count, err
}

func (s Store) DeleteProduct(product *model.Product) error {
	return s.db.Delete(product).Error
}
