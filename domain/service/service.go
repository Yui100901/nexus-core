package service

import (
	"context"
	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"
	"time"

	"gorm.io/gorm"
)

//
// @Author yfy2001
// @Date 2026/3/26 14 52
//

var (
	productRepo        = repository.NewProductRepository()
	productVersionRepo = repository.NewProductVersionRepository()
	nodeRepo           = repository.NewNodeRepository()
	licenseRepo        = repository.NewLicenseRepository()
)

// GetLicenseEntityByID 获取license实体
func GetLicenseEntityByID(ctx context.Context, db *gorm.DB, id uint) (*entity.License, error) {
	pLicense, err := licenseRepo.GetByID(ctx, db, id)
	if err != nil {
		return nil, err
	}
	if pLicense == nil {
		return nil, nil
	}
	return hydrateLicenseEntity(pLicense), nil
}

// GetLicenseEntityByKey 获取license实体
func GetLicenseEntityByKey(ctx context.Context, db *gorm.DB, key string) (*entity.License, error) {
	pLicense, err := licenseRepo.GetByKey(ctx, db, key)
	if err != nil {
		return nil, err
	}
	if pLicense == nil {
		return nil, nil
	}
	return hydrateLicenseEntity(pLicense), nil
}

func ToEntityLicense(pLicense *model.License) *entity.License {
	return &entity.License{
		ID:               pLicense.ID,
		LifecycleVersion: pLicense.LifecycleVersion,
		ProductID:        pLicense.ProductID,
		LicenseKey:       pLicense.LicenseKey,
		ValidityHours:    pLicense.ValidityHours,
		IssuedAt:         pLicense.CreatedAt,
		ActivatedAt:      pLicense.ActivatedAt,
		ExpiredAt:        pLicense.ExpiredAt,
		Status:           entity.LicenseStatus(pLicense.Status),
		Remark:           pLicense.Remark,
		MaxNodes:         pLicense.MaxNodes,
		CurrentNodeCount: pLicense.CurrentNodeCount,
		MaxConcurrent:    pLicense.MaxConcurrent,
		FeatureMask:      pLicense.FeatureMask,
	}
}

// 到期状态按读取时刻计算。查询不能将旧快照的状态写回并覆盖并发续期或吊销。
func hydrateLicenseEntity(pLicense *model.License) *entity.License {
	license := ToEntityLicense(pLicense)
	license.Status = license.CalculateStatus(time.Now())
	return license
}

// GetNodeEntityByID 获取node实体
func GetNodeEntityByID(ctx context.Context, db *gorm.DB, id uint) (*entity.Node, error) {
	pNode, err := nodeRepo.GetByID(ctx, db, id)
	if err != nil {
		return nil, err
	}
	if pNode == nil {
		return nil, nil
	}
	return ToEntityNode(pNode), nil
}

// GetNodeEntityByCode 获取node实体
func GetNodeEntityByCode(ctx context.Context, db *gorm.DB, code string) (*entity.Node, error) {
	pNode, err := nodeRepo.GetByDeviceCode(ctx, db, code)
	if err != nil {
		return nil, err
	}
	if pNode == nil {
		return nil, nil
	}
	return ToEntityNode(pNode), nil
}

func ToEntityNode(pNode *model.Node) *entity.Node {
	metadata := string(pNode.Metadata)
	return &entity.Node{
		ID:         pNode.ID,
		DeviceCode: pNode.DeviceCode,
		Status:     pNode.Status,
		Metadata:   &metadata,
	}
}

// GetProductEntityByID 获取产品实体
func GetProductEntityByID(ctx context.Context, db *gorm.DB, id uint) (*entity.Product, error) {
	pProduct, err := productRepo.GetByID(ctx, db, id)
	if err != nil {
		return nil, err
	}
	if pProduct == nil {
		return nil, nil
	}
	pVersionList, err := productVersionRepo.ListByProductID(ctx, db, id)
	if err != nil {
		return nil, err
	}
	return ToEntityProduct(pProduct, pVersionList), nil
}

// heartbeatProduct reads one snapshot without materializing the release history.
// The target uses the unique (product_id, version_code) index and the minimum
// uses the version primary key. Keep both joins optional so a missing version
// cannot mask product_invalid or product_disabled. Date comparisons stay in Go.
func heartbeatProduct(ctx context.Context, db *gorm.DB, productID uint, code string) (*entity.Product, error) {
	var row struct {
		ID            uint
		Status        entity.ProductStatus
		TargetID      *uint
		TargetCode    string
		TargetStatus  int
		TargetRelease *time.Time
		MinID         *uint
		MinCode       string
		MinStatus     int
		MinRelease    *time.Time
	}
	result := db.WithContext(ctx).Model(&model.Product{}).
		Select(`product.id, product.status,
			target.id AS target_id, target.version_code AS target_code,
			target.status AS target_status, target.release_date AS target_release,
			minimum.id AS min_id, minimum.version_code AS min_code,
			minimum.status AS min_status, minimum.release_date AS min_release`).
		Joins(`LEFT JOIN product_version AS target ON target.product_id = product.id
			AND target.version_code = ? AND target.deleted_at IS NULL`, code).
		Joins(`LEFT JOIN product_version AS minimum ON minimum.id = product.min_supported_version_id
			AND minimum.product_id = product.id AND minimum.deleted_at IS NULL`).
		Where("product.id = ?", productID).Find(&row)
	if result.Error != nil || result.RowsAffected == 0 {
		return nil, result.Error
	}
	p := &entity.Product{ID: row.ID, Status: row.Status, MinSupportedVersionID: row.MinID}
	if row.TargetID != nil {
		p.VersionList = append(p.VersionList, entity.Version{
			ID: *row.TargetID, VersionCode: row.TargetCode,
			Status: row.TargetStatus, ReleaseDate: row.TargetRelease,
		})
	}
	if row.MinID != nil && (row.TargetID == nil || *row.MinID != *row.TargetID) {
		p.VersionList = append(p.VersionList, entity.Version{
			ID: *row.MinID, VersionCode: row.MinCode,
			Status: row.MinStatus, ReleaseDate: row.MinRelease,
		})
	}
	return p, nil
}

func ToEntityProduct(pProduct *model.Product, pVersionList []model.ProductVersion) *entity.Product {
	var versionList []entity.Version
	for _, v := range pVersionList {
		version := *ToEntityVersion(&v)
		versionList = append(versionList, version)
	}
	return &entity.Product{
		Status:                entity.ProductStatus(pProduct.Status),
		ID:                    pProduct.ID,
		Name:                  pProduct.Name,
		Description:           pProduct.Description,
		MinSupportedVersionID: pProduct.MinSupportedVersionID,
		VersionList:           versionList,
	}
}

func ToEntityVersion(pVersion *model.ProductVersion) *entity.Version {
	return &entity.Version{
		ID:          pVersion.ID,
		VersionCode: pVersion.VersionCode,
		ReleaseDate: pVersion.ReleaseDate,
		Description: pVersion.Description,
		Status:      pVersion.Status,
	}
}
