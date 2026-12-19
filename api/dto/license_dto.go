package dto

import (
	"errors"
)

type BatchCreateLicenseCommand struct {
	ProductID     uint    `json:"product_id" binding:"required"`
	ValidityHours int     `json:"validity_hours" binding:"required"`
	MaxNodes      int     `json:"max_nodes"`
	MaxConcurrent int     `json:"max_concurrent"`
	Remark        *string `json:"remark"`
	Count         int     `json:"count" binding:"required"`
}

type RestoreLicenseCommand struct {
	ID uint `json:"id" binding:"required"`
}

// -------------------- Command --------------------

// CreateLicenseCommand 创建许可证的命令对象
// @Description Command to create a license
// @Tags License
type CreateLicenseCommand struct {
	ProductID     uint    `json:"product_id" binding:"required"`     // 授权范围列表
	ValidityHours int     `json:"validity_hours" binding:"required"` // 有效时长（小时）
	MaxNodes      int     `json:"max_nodes"`                         // 最大节点数
	MaxConcurrent int     `json:"max_concurrent"`                    // 并发限制
	Remark        *string `json:"remark"`                            // 备注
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
	ID             uint    `json:"id"`               // 许可证ID
	ProductID      uint    `json:"product_id"`       // 产品ID
	LicenseKeyHint string  `json:"license_key_hint"` // 脱敏标识
	ValidityHours  int     `json:"validity_hours"`   // 有效时长（小时）
	Status         int     `json:"status"`           // 状态
	Remark         *string `json:"remark"`           // 备注
}

// UpdateLicenseCommand 更新许可证的命令对象
// @Description Command to update a license
type UpdateLicenseCommand struct {
	ID            uint    `json:"id"` // 许可证ID
	MaxNodes      int     `json:"max_nodes"`
	MaxConcurrent int     `json:"max_concurrent"`
	FeatureMask   string  `json:"feature_mask"`
	Remark        *string `json:"remark"` // 备注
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
