package dto

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// InitialFeatureMask 保持省略时的空字符串默认值，同时拒绝 JSON null。
type InitialFeatureMask string

func (m *InitialFeatureMask) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return errors.New("feature_mask must not be null")
	}
	return json.Unmarshal(data, (*string)(m))
}

type BatchCreateLicenseCommand struct {
	ProductID     uint               `json:"product_id" binding:"required"`
	ValidityHours int                `json:"validity_hours" binding:"required"`
	MaxNodes      int                `json:"max_nodes"`
	MaxConcurrent int                `json:"max_concurrent"`
	FeatureMask   InitialFeatureMask `json:"feature_mask" swaggertype:"string" maxLength:"255"` // 初始功能掩码，省略或空字符串表示无附加功能
	Remark        *string            `json:"remark"`
	Count         int                `json:"count" binding:"required"`
}

type RestoreLicenseCommand struct {
	ID uint `json:"id" binding:"required"`
}

// -------------------- Command --------------------

// CreateLicenseCommand 创建许可证的命令对象
// @Description Command to create a license
// @Tags License
type CreateLicenseCommand struct {
	ProductID     uint               `json:"product_id" binding:"required"`                     // 授权范围列表
	ValidityHours int                `json:"validity_hours" binding:"required"`                 // 有效时长（小时）
	MaxNodes      int                `json:"max_nodes"`                                         // 最大节点数
	MaxConcurrent int                `json:"max_concurrent"`                                    // 并发限制
	FeatureMask   InitialFeatureMask `json:"feature_mask" swaggertype:"string" maxLength:"255"` // 初始功能掩码，省略或空字符串表示无附加功能
	Remark        *string            `json:"remark"`                                            // 备注
}

// Validate 对 CreateLicenseCommand 做轻量校验，供 controller / service 使用
func (c *CreateLicenseCommand) Validate() error {
	if c == nil {
		return errors.New("command is nil")
	}
	if c.ValidityHours <= 0 {
		return errors.New("validity_hours must be > 0")
	}
	if c.MaxNodes < 0 {
		return errors.New("max_nodes must be >= 0")
	}
	if c.MaxConcurrent < 0 {
		return errors.New("max_concurrent must be >= 0")
	}
	if c.ProductID <= 0 {
		return errors.New("product_id must be > 0")
	}

	return nil
}

type LookupLicenseCommand struct {
	LicenseKey string `json:"license_key" binding:"required"`
}

type LicenseData struct {
	ID               uint       `json:"id"`               // 许可证ID
	ProductID        uint       `json:"product_id"`       // 产品ID
	LicenseKeyHint   string     `json:"license_key_hint"` // 脱敏标识
	ValidityHours    int        `json:"validity_hours"`   // 有效时长（小时）
	ActivatedAt      *time.Time `json:"activated_at"`
	ExpiredAt        *time.Time `json:"expired_at"`
	CurrentNodeCount int        `json:"current_node_count"`
	MaxNodes         int        `json:"max_nodes"`
	MaxConcurrent    int        `json:"max_concurrent"`
	FeatureMask      string     `json:"feature_mask"`
	Status           int        `json:"status"` // 状态
	Remark           *string    `json:"remark"` // 备注
}

// UpdateLicenseCommand 更新许可证的命令对象
// @Description 仅更新提供的字段，至少提交一项。备注可用 null 清除，其他字段不接受 null。
type UpdateLicenseCommand struct {
	ID            uint    `json:"id,omitempty"`                             // 兼容旧入口。PATCH 以路径为准
	MaxNodes      *int    `json:"max_nodes,omitempty" minimum:"0"`          // 最大节点数，0 表示不限
	MaxConcurrent *int    `json:"max_concurrent,omitempty" minimum:"0"`     // 最大并发数，0 表示不限
	FeatureMask   *string `json:"feature_mask,omitempty" maxLength:"255"`   // 空字符串清除功能掩码
	Remark        *string `json:"remark,omitempty" extensions:"x-nullable"` // null 清除备注，空字符串保存为空字符串
	ClearRemark   bool    `json:"-"`
}

// 普通指针无法区分字段缺失与 JSON null。保留类型校验，并单独处理显式 null。
func (cmd *UpdateLicenseCommand) UnmarshalJSON(data []byte) error {
	type fields UpdateLicenseCommand
	var decoded fields
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for field, value := range raw {
		if string(value) != "null" {
			continue
		}
		switch strings.ToLower(field) {
		case "remark":
			decoded.ClearRemark = true
		case "max_nodes", "max_concurrent", "feature_mask", "id":
			return fmt.Errorf("%s must not be null", field)
		}
	}
	*cmd = UpdateLicenseCommand(decoded)
	return nil
}

// UpdateLicenseStatusCommand 更新许可证状态的命令对象
type UpdateLicenseStatusCommand struct {
	ID uint `json:"id" binding:"required"` // 许可证ID
}

type RenewLicenseCommand struct {
	OperationID string `json:"operation_id,omitempty"` // 可选，同一授权内的续期幂等标识
	ID          uint   `json:"id"`
	ExtraHours  int    `json:"extra_hours" binding:"required"`
}
