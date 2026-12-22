package service

import (
	"context"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"

	"gorm.io/gorm"
)

// GetLicenseEntityByID 获取license实体
func GetLicenseEntityByID(ctx context.Context, db *gorm.DB, id uint) (*entity.License, error) {
	pLicense, err := repository.Use(db.WithContext(ctx)).LicenseByID(id)
	if repository.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return hydrateLicenseEntity(pLicense), nil
}

// GetLicenseEntityByKey 获取license实体
func GetLicenseEntityByKey(ctx context.Context, db *gorm.DB, key string) (*entity.License, error) {
	pLicense, err := repository.Use(db.WithContext(ctx)).LicenseByKey(key)
	if repository.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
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
	pNode, err := repository.Use(db.WithContext(ctx)).NodeByID(id)
	if repository.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return ToEntityNode(pNode), nil
}

// GetNodeEntityByCode 获取node实体
func GetNodeEntityByCode(ctx context.Context, db *gorm.DB, code string) (*entity.Node, error) {
	pNode, err := repository.Use(db.WithContext(ctx)).NodeByDeviceCode(code)
	if repository.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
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
	store := repository.Use(db.WithContext(ctx))
	pProduct, err := store.ProductByID(id)
	if repository.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pVersionList, err := store.ProductVersions(id)
	if err != nil {
		return nil, err
	}
	return ToEntityProduct(pProduct, pVersionList), nil
}

func ToEntityProduct(pProduct *model.Product, pVersionList []model.ProductVersion) *entity.Product {
	var versionList []entity.Version
	if len(pVersionList) > 0 {
		versionList = make([]entity.Version, len(pVersionList))
		for i := range pVersionList {
			versionList[i] = *ToEntityVersion(&pVersionList[i])
		}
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
