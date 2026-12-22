package entity

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Product holds the versions belonging to a single product. Admission reads
// may project only the requested version and the minimum supported version.
type Product struct {
	Status                ProductStatus
	ID                    uint
	Name                  string
	Description           *string
	MinSupportedVersionID *uint
	VersionList           []Version
}

// Version codes are exact lookup keys. Release instants determine precedence.
type Version struct {
	ID          uint
	VersionCode string
	ReleaseDate *time.Time
	Description *string
	Status      int
}

type VersionStatus int

const (
	VersionStatusUnreleased VersionStatus = iota
	VersionStatusAvailable
	VersionStatusDeprecated
)

type ProductStatus int

const (
	ProductStatusEnabled ProductStatus = iota + 1
	ProductStatusDisabled
	ProductStatusDeprecated
)

func (s ProductStatus) Valid() bool {
	switch s {
	case ProductStatusEnabled, ProductStatusDisabled, ProductStatusDeprecated:
		return true
	default:
		return false
	}
}

// Enabled fails closed for legacy or unrecognized status values.
func (s ProductStatus) Enabled() bool { return s == ProductStatusEnabled }

// ProductPatch preserves the difference between omitted fields and an
// explicitly empty description.
type ProductPatch struct {
	Name, Description *string
	Status            *ProductStatus
}

func (p ProductPatch) Validate() error {
	if p.Name != nil && strings.TrimSpace(*p.Name) == "" {
		return errors.New("name is required")
	}
	if p.Status != nil && !p.Status.Valid() {
		return errors.New("product status must be 1, 2 or 3")
	}
	if p == (ProductPatch{}) {
		return errors.New("no product fields to update")
	}
	return nil
}

// SuspendsAccess applies even if a product was already suspended. Repeating
// the operation must fence any pending heartbeat in shared-seat mode.
func (p ProductPatch) SuspendsAccess() bool { return p.Status != nil && !p.Status.Enabled() }

func NewVersion(versionCode string, releaseDate *time.Time, description *string) (*Version, error) {
	if versionCode == "" {
		return nil, fmt.Errorf("version code cannot be empty")
	}
	return &Version{
		VersionCode: versionCode,
		ReleaseDate: releaseDate,
		Description: description,
		Status:      int(VersionStatusAvailable),
	}, nil
}

func (v Version) IsDraft() bool { return VersionStatus(v.Status) == VersionStatusUnreleased }

func (v Version) IsAvailable() bool {
	return VersionStatus(v.Status) == VersionStatusAvailable && v.ReleaseDate != nil
}

// PublishAt transitions only a draft. The caller supplies either the original
// scheduled instant or the time of a manual release.
func (v *Version) PublishAt(at time.Time) bool {
	if !v.IsDraft() {
		return false
	}
	v.Status = int(VersionStatusAvailable)
	v.ReleaseDate = &at
	return true
}

// ScheduledFor rechecks a scan candidate after acquiring the version lock.
func (v Version) ScheduledFor(at time.Time) bool {
	return v.IsDraft() && v.ReleaseDate != nil && !at.IsZero() && v.ReleaseDate.Equal(at)
}

// DueVersions orders absolute instants rather than zone-dependent date text.
// The first release sets the initial minimum, so ties must be deterministic.
func DueVersions(versions []Version, now time.Time) []Version {
	var due []Version
	for _, v := range versions {
		if v.IsDraft() && v.ReleaseDate != nil && !v.ReleaseDate.IsZero() && !v.ReleaseDate.After(now) {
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
	return due
}

func (p *Product) IsMinimumVersion(id uint) bool {
	return p.MinSupportedVersionID != nil && *p.MinSupportedVersionID == id
}

func (p *Product) SetMinSupportedVersion(versionID uint) error {
	version, err := p.GetVersionByID(versionID)
	if err != nil {
		return err
	}
	if !version.IsAvailable() {
		return fmt.Errorf("version with ID %d is not enabled", versionID)
	}
	p.MinSupportedVersionID = &versionID
	return nil
}

func (p *Product) ExistsVersionCode(versionCode string) bool {
	for _, v := range p.VersionList {
		if v.VersionCode == versionCode {
			return true
		}
	}
	return false
}

// ReleaseVersion preserves the scheduled time and the first minimum. Repeated
// publication of an already available version is idempotent for this helper.
func (p *Product) ReleaseVersion(versionID uint, releaseDate time.Time) error {
	v, err := p.GetVersionByID(versionID)
	if err != nil {
		return err
	}
	if VersionStatus(v.Status) == VersionStatusAvailable {
		return nil
	}
	if v.ReleaseDate != nil {
		releaseDate = *v.ReleaseDate
	}
	if !v.PublishAt(releaseDate) {
		return fmt.Errorf("version with ID %d is not a draft", versionID)
	}
	if p.MinSupportedVersionID == nil {
		p.MinSupportedVersionID = &versionID
	}
	return nil
}

func (p *Product) CheckVersionSupportedById(versionID uint) bool {
	v, err := p.GetVersionByID(versionID)
	return err == nil && p.IsVersionSupported(*v)
}

func (p *Product) CheckVersionSupportedByCode(code string) bool {
	v, err := p.GetVersionByCode(code)
	return err == nil && p.IsVersionSupported(*v)
}

func (p *Product) IsVersionSupported(target Version) bool {
	if !target.IsAvailable() || p.MinSupportedVersionID == nil {
		return false
	}
	minimum, err := p.GetVersionByID(*p.MinSupportedVersionID)
	return err == nil && minimum.ReleaseDate != nil && !target.ReleaseDate.Before(*minimum.ReleaseDate)
}

func (p *Product) GetVersionByID(versionID uint) (*Version, error) {
	for i := range p.VersionList {
		if p.VersionList[i].ID == versionID {
			return &p.VersionList[i], nil
		}
	}
	return nil, fmt.Errorf("version with ID %d not found", versionID)
}

func (p *Product) GetVersionByCode(versionCode string) (*Version, error) {
	for i := range p.VersionList {
		if p.VersionList[i].VersionCode == versionCode {
			return &p.VersionList[i], nil
		}
	}
	return nil, fmt.Errorf("version with code %s not found", versionCode)
}
