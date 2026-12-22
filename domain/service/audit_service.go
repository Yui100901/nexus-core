package service

import (
	"context"
	"encoding/json"
	"time"

	"nexus-core/persistence/model"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type AuditLogData struct {
	ID           uint            `json:"id"`
	ResourceType string          `json:"resource_type"`
	ResourceID   uint            `json:"resource_id"`
	Action       string          `json:"action"`
	Operator     string          `json:"operator"`
	Data         json.RawMessage `json:"data"`
	CreatedAt    time.Time       `json:"created_at"`
}

type ListAuditLogsCommand struct {
	ResourceType *string
	ResourceID   *uint
	Action       *string
	Limit        int
	Offset       int
}

type AuditService struct {
	rt *Runtime
}

// Audit 读取当前应用的审计日志。
func (r *Runtime) Audit() *AuditService {
	return &AuditService{rt: r}
}

// Deprecated: use Runtime.Audit to bind a specific application instance.
func NewAuditService() *AuditService {
	return (*Runtime)(nil).Audit()
}

func (s *AuditService) ListAuditLogs(ctx context.Context, cmd ListAuditLogsCommand) ([]AuditLogData, error) {
	limit := cmd.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	query := s.rt.db().WithContext(ctx).Model(&model.AuditLog{}).Order("id DESC").Limit(limit)
	if cmd.Offset > 0 {
		query = query.Offset(cmd.Offset)
	}
	if cmd.ResourceType != nil && *cmd.ResourceType != "" {
		query = query.Where("resource_type = ?", *cmd.ResourceType)
	}
	if cmd.ResourceID != nil {
		query = query.Where("resource_id = ?", *cmd.ResourceID)
	}
	if cmd.Action != nil && *cmd.Action != "" {
		query = query.Where("action = ?", *cmd.Action)
	}

	var logs []model.AuditLog
	if err := query.Find(&logs).Error; err != nil {
		return nil, WrapInternal("list audit logs failed", err)
	}

	data := make([]AuditLogData, 0, len(logs))
	for i := range logs {
		data = append(data, toAuditLogData(&logs[i]))
	}
	return data, nil
}

type auditOperatorKey struct{}

func WithAuditOperator(ctx context.Context, operator string) context.Context {
	return context.WithValue(ctx, auditOperatorKey{}, operator)
}

func auditOperator(ctx context.Context) string {
	if operator, ok := ctx.Value(auditOperatorKey{}).(string); ok && operator != "" {
		return operator
	}
	return "system"
}

func recordAuditLog(ctx context.Context, db *gorm.DB, resourceType string, resourceID uint, action string, data interface{}) error {
	if db == nil {
		// Audit must use the same handle as the change it records.
		return ErrInternal("missing audit database")
	}
	payload := datatypes.JSON([]byte("{}"))
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			return WrapInternal("serialize audit data failed", err)
		}
		payload = datatypes.JSON(raw)
	}

	log := model.AuditLog{
		ResourceType: resourceType,
		ResourceID:   resourceID,
		Action:       action,
		Operator:     auditOperator(ctx),
		Data:         payload,
	}
	if err := db.WithContext(ctx).Create(&log).Error; err != nil {
		return WrapInternal("write audit log failed", err)
	}
	return nil
}

func toAuditLogData(log *model.AuditLog) AuditLogData {
	data := json.RawMessage(log.Data)
	if len(data) == 0 || !json.Valid(data) {
		data = json.RawMessage(`{}`)
	}
	return AuditLogData{
		ID:           log.ID,
		ResourceType: log.ResourceType,
		ResourceID:   log.ResourceID,
		Action:       log.Action,
		Operator:     log.Operator,
		Data:         data,
		CreatedAt:    log.CreatedAt,
	}
}
