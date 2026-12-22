package repository

import "nexus-core/persistence/model"

// AuditFilter preserves a resource ID of zero as an explicit filter.
type AuditFilter struct {
	ResourceType, Action *string
	ResourceID           *uint
	Page
}

func (s Store) AuditLogs(filter AuditFilter) ([]model.AuditLog, error) {
	q := s.db.Model(&model.AuditLog{}).Order("id DESC")
	if filter.ResourceType != nil && *filter.ResourceType != "" {
		q = q.Where("resource_type = ?", *filter.ResourceType)
	}
	if filter.ResourceID != nil {
		q = q.Where("resource_id = ?", *filter.ResourceID)
	}
	if filter.Action != nil && *filter.Action != "" {
		q = q.Where("action = ?", *filter.Action)
	}
	var logs []model.AuditLog
	err := filter.apply(q).Find(&logs).Error
	return logs, err
}

func (s Store) AppendAudit(log *model.AuditLog) error {
	return s.db.Create(log).Error
}

// DeviceCodes resolves snapshot IDs in bounded batches. Missing or removed
// nodes retain their stable internal IDs but no longer expose a device code.
func (s Store) DeviceCodes(ids []uint) (map[uint]string, error) {
	codes := make(map[uint]string, len(ids))
	for len(ids) > 0 {
		n := min(len(ids), 500)
		var batch []model.Node
		if err := s.db.Select("id", "device_code").Where("id IN ?", ids[:n]).Find(&batch).Error; err != nil {
			return nil, err
		}
		for _, row := range batch {
			codes[row.ID] = row.DeviceCode
		}
		ids = ids[n:]
	}
	return codes, nil
}

func (s Store) RecentNodeHeartbeats(page Page) ([]model.Node, error) {
	var rows []model.Node
	q := s.db.Order("last_seen_at IS NULL ASC, last_seen_at DESC, id DESC")
	err := page.apply(q).Find(&rows).Error
	return rows, err
}
