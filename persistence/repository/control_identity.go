package repository

import (
	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
)

// ClaimControlToken stores only digests. A binding without a credential can
// be claimed once, otherwise the previous digest must match.
func (s Store) ClaimControlToken(nodeID, licenseID uint, previous, next string) (bool, error) {
	res := s.db.Model(&model.NodeLicenseBinding{}).
		Where("node_id = ? AND license_id = ? AND status = ?", nodeID, licenseID, entity.BindingStatusBound).
		Where("control_token_hash IS NULL OR control_token_hash = '' OR control_token_hash = ?", previous).
		Update("control_token_hash", next)
	return res.RowsAffected > 0, res.Error
}

func (s Store) ControlIdentity(digest string) (nodeID, bindingID uint, err error) {
	var binding model.NodeLicenseBinding
	err = s.db.Select("id", "node_id").Where("control_token_hash = ? AND status = ?", digest, entity.BindingStatusBound).
		First(&binding).Error
	return binding.NodeID, binding.ID, err
}

// ControlBinding limits an authorization check to one enrolled binding.
// A server-side dispatch has no bearer and checks for an existing credential.
func (s Store) ControlBinding(nodeID, bindingID uint, digest string) (*model.NodeLicenseBinding, error) {
	query := s.db.Where("id = ? AND node_id = ? AND status = ? AND control_token_hash <> ''", bindingID, nodeID, entity.BindingStatusBound)
	if digest != "" {
		query = query.Where("control_token_hash = ?", digest)
	}
	var binding model.NodeLicenseBinding
	err := query.First(&binding).Error
	if err != nil {
		return nil, err
	}
	return &binding, nil
}

func (s Store) ControlLicense(licenseID, productID uint) (*model.License, error) {
	var license model.License
	err := s.db.Where("id = ? AND product_id = ?", licenseID, productID).First(&license).Error
	if err != nil {
		return nil, err
	}
	return &license, nil
}
