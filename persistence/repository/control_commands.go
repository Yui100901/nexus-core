package repository

import (
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type ControlCommandFilter struct {
	NodeID     *uint
	Identifier string
	Status     *int
	Page       Page
}

func (s Store) ControlCommands(filter ControlCommandFilter) ([]model.ControlCommand, error) {
	query := s.db.Model(&model.ControlCommand{}).Order("id DESC")
	if filter.NodeID != nil {
		query = query.Where("node_id = ?", *filter.NodeID)
	}
	if filter.Identifier != "" {
		query = query.Where("service_identifier LIKE ?", "%"+filter.Identifier+"%")
	}
	if filter.Status != nil {
		query = query.Where("status = ?", *filter.Status)
	}
	var rows []model.ControlCommand
	err := filter.Page.apply(query).Find(&rows).Error
	return rows, err
}

func (s Store) ControlCommandByID(id uint) (*model.ControlCommand, error) {
	return firstByID[model.ControlCommand](s.db, id)
}

func (s Store) ControlCommandForBinding(id, nodeID, bindingID uint) (*model.ControlCommand, error) {
	return firstByID[model.ControlCommand](s.db.Where("node_id = ? AND binding_id = ?", nodeID, bindingID), id)
}

func (s Store) InsertControlCommand(command *model.ControlCommand) error {
	return s.db.Create(command).Error
}

func (s Store) InsertControlEvent(event *model.ControlCommandLog) error {
	return s.db.Create(event).Error
}

func (s Store) MarkControlCommandSent(command *model.ControlCommand, now time.Time) (bool, error) {
	res := s.db.Model(&model.ControlCommand{}).
		Where("id = ? AND binding_id = ? AND status = ?", command.ID, command.BindingID, command.Status).
		Updates(map[string]any{"status": entity.ControlCommandSent, "sent_at": now})
	return res.RowsAffected > 0, res.Error
}

type ControlResult struct {
	Status          entity.ControlCommandStatus
	Data            []byte
	Message         *string
	CompletedAt     *time.Time
	DispatchFailure bool
}

// SaveControlResult applies the domain transition and checks ownership in
// one write. A zero-row result may be an idempotent replay. The caller
// compares the stored receipt before deciding whether to emit a new event.
func (s Store) SaveControlResult(commandID, bindingID uint, result ControlResult) (bool, error) {
	sources := result.Status.ResultSources(result.DispatchFailure)
	if len(sources) == 0 {
		return false, nil
	}
	res := s.db.Model(&model.ControlCommand{}).
		Where("id = ? AND binding_id = ? AND status IN ?", commandID, bindingID, sources).
		Updates(map[string]any{"status": result.Status, "result": datatypes.JSON(result.Data), "error_message": result.Message, "completed_at": result.CompletedAt})
	return res.RowsAffected > 0, res.Error
}

func (s Store) inFlightCommands() *gorm.DB {
	return s.db.Model(&model.ControlCommand{}).Where("status IN ? AND completed_at IS NULL", entity.InFlightControlStatuses())
}

// PendingControlCommandIDs counts and pages the same authorized set. A nil
// allowlist includes all enabled services for the product. An explicit empty
// list must not fall back to that behavior.
func (s Store) PendingControlCommandIDs(nodeID, bindingID, productID uint, allowed []string) ([]uint, int, error) {
	services := s.db.Model(&model.ControlService{}).Select("identifier").
		Where("status = ? AND (product_id IS NULL OR product_id = ?)", entity.ServiceStatusEnabled, productID)
	if allowed != nil {
		services = services.Where("identifier IN ?", allowed)
	}
	var rows []struct {
		ID    uint
		Total int
	}
	err := s.inFlightCommands().Select("id, COUNT(*) OVER () AS total").
		Where("node_id = ? AND binding_id = ?", nodeID, bindingID).
		Where("service_identifier IN (?)", services).
		Order("id DESC").Limit(10).Find(&rows).Error
	if err != nil {
		return nil, 0, err
	}
	ids := make([]uint, len(rows))
	var count int
	for i, row := range rows {
		ids[i] = row.ID
		count = row.Total
	}
	return ids, count, nil
}
