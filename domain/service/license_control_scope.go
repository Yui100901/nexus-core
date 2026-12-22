package service

import (
	"context"
	"slices"
	"strings"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"

	"gorm.io/gorm"
)

const (
	scopeAll       = "all"
	scopeAllowlist = "allowlist"
	scopeNone      = "none"
)

type ServiceScopeSelection struct {
	Mode               string   `json:"mode" enums:"all,allowlist,none"`
	ServiceIdentifiers []string `json:"service_identifiers"`
}

type ServiceScopeOption struct {
	Identifier string `json:"identifier"`
	Name       string `json:"name"`
	ProductID  *uint  `json:"product_id"`
	Status     int    `json:"status"`
	Allowed    bool   `json:"allowed"`
}

type LicenseServiceScopeData struct {
	ServiceScopeSelection
	LicenseID uint                 `json:"license_id"`
	ProductID uint                 `json:"product_id"`
	Legacy    bool                 `json:"legacy"`
	Services  []ServiceScopeOption `json:"services"`
}

// Read the mode and its members in a single snapshot. A separate read of
// legacy mode followed by an empty list from a concurrent removal would grant all.
func loadServiceScope(db *gorm.DB, licenseID uint) (*LicenseServiceScopeData, error) {
	rows, err := repository.Use(db).LicenseScope(licenseID)
	if err != nil {
		return nil, WrapInternal("read license service scope failed", err)
	}
	if len(rows) == 0 {
		return nil, ErrNotFound("license not found")
	}
	scope := &LicenseServiceScopeData{LicenseID: licenseID, ProductID: rows[0].ProductID, Legacy: rows[0].Mode == ""}
	scope.Mode = rows[0].Mode
	scope.ServiceIdentifiers = []string{}
	if scope.Legacy {
		scope.Mode = scopeAll
		if rows[0].Identifier != nil {
			scope.Mode = scopeAllowlist
		}
	}
	switch scope.Mode {
	case scopeAllowlist:
		for _, row := range rows {
			if row.Identifier != nil && row.Status == int(entity.ScopeStatusEnabled) {
				scope.ServiceIdentifiers = append(scope.ServiceIdentifiers, *row.Identifier)
			}
		}
	case scopeAll, scopeNone:
	default:
		return nil, ErrForbidden("unknown license service scope")
	}
	return scope, nil
}

func (scope *LicenseServiceScopeData) allows(identifier string) bool {
	return scope.Mode == scopeAll || scope.Mode == scopeAllowlist && slices.Contains(scope.ServiceIdentifiers, identifier)
}

// The handshake names no service. Restricted licenses need at least one
// enabled, applicable service. Each command and receipt checks its own service.
func validateLicenseControlServiceScope(db *gorm.DB, licenseID uint, serviceDef *model.ControlService) error {
	scope, err := loadServiceScope(db, licenseID)
	if err != nil {
		return err
	}
	if serviceDef != nil {
		if scope.allows(serviceDef.Identifier) {
			return nil
		}
	} else if scope.Mode == scopeAll {
		return nil
	} else if len(scope.ServiceIdentifiers) > 0 {
		allowed, err := repository.Use(db).HasApplicableService(scope.ProductID, ControlServiceStatusEnabled, scope.ServiceIdentifiers)
		if err != nil {
			return WrapInternal("check allowed services failed", err)
		}
		if allowed {
			return nil
		}
	}
	return ErrForbidden("license does not allow control service")
}

func (s *LicenseService) GetServiceScope(ctx context.Context, id uint) (*LicenseServiceScopeData, error) {
	return describeServiceScope(s.rt.db().WithContext(ctx), id)
}

func describeServiceScope(db *gorm.DB, id uint) (*LicenseServiceScopeData, error) {
	scope, err := loadServiceScope(db, id)
	if err != nil {
		return nil, err
	}
	rows, err := repository.Use(db).ApplicableServices(scope.ProductID)
	if err != nil {
		return nil, WrapInternal("list applicable control services failed", err)
	}
	scope.Services = make([]ServiceScopeOption, len(rows))
	for i, row := range rows {
		scope.Services[i] = ServiceScopeOption{
			Identifier: row.Identifier, Name: row.Name, ProductID: row.ProductID, Status: row.Status,
			Allowed: row.Status == ControlServiceStatusEnabled && scope.allows(row.Identifier),
		}
	}
	return scope, nil
}

func (selection *ServiceScopeSelection) normalize() error {
	switch selection.Mode {
	case scopeAll, scopeNone:
		if len(selection.ServiceIdentifiers) != 0 {
			return ErrBadRequest("service identifiers require allowlist mode")
		}
	case scopeAllowlist:
		if selection.ServiceIdentifiers == nil {
			return ErrBadRequest("service_identifiers array required")
		}
		if len(selection.ServiceIdentifiers) == 0 {
			selection.Mode = scopeNone
		}
	default:
		return ErrBadRequest("invalid service scope mode")
	}
	seen := map[string]bool{}
	for _, name := range selection.ServiceIdentifiers {
		if name == "" || strings.TrimSpace(name) != name || seen[name] {
			return ErrBadRequest("invalid or duplicate service identifier")
		}
		seen[name] = true
	}
	return nil
}

func (s *LicenseService) ReplaceServiceScope(ctx context.Context, id uint, selection ServiceScopeSelection) (*LicenseServiceScopeData, error) {
	if err := selection.normalize(); err != nil {
		return nil, err
	}
	var result *LicenseServiceScopeData
	err := s.rt.db().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Serialize replacements on the parent row, including currently empty scopes.
		store := repository.Use(tx)
		err := store.LockLicenseForScope(id)
		if repository.IsNotFound(err) {
			return ErrNotFound("license not found")
		}
		if err != nil {
			return WrapInternal("lock license failed", err)
		}
		before, err := describeServiceScope(tx, id)
		if err != nil {
			return err
		}
		enabled := map[string]bool{}
		for _, option := range before.Services {
			enabled[option.Identifier] = option.Status == ControlServiceStatusEnabled
		}
		members := make([]model.LicenseServiceScope, 0, len(selection.ServiceIdentifiers))
		for _, identifier := range selection.ServiceIdentifiers {
			if !enabled[identifier] {
				return ErrForbidden("service is unavailable for this product")
			}
			members = append(members, model.LicenseServiceScope{LicenseID: id, ServiceIdentifier: identifier, Status: int(entity.ScopeStatusEnabled)})
		}
		if err := store.SetLicenseScopeMode(id, selection.Mode); err != nil {
			return WrapInternal("save service scope mode failed", err)
		}
		// The unique index includes soft-deleted rows. Replace this license's
		// membership only, retaining the before/after selection in the audit trail.
		if err := store.ClearLicenseScopeMembers(id); err != nil {
			return WrapInternal("clear service scope failed", err)
		}
		if len(members) > 0 {
			if err := store.AddLicenseScopeMembers(members); err != nil {
				return WrapInternal("save service scope failed", err)
			}
		}
		result, err = describeServiceScope(tx, id)
		if err != nil {
			return err
		}
		return recordAuditLog(ctx, tx, "license", id, "service_scope_update", map[string]any{
			"license_id": id, "product_id": before.ProductID, "before": before.ServiceScopeSelection, "after": result.ServiceScopeSelection,
		})
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
