package dto

type AccessBaseCommand struct {
	DeviceCode  string `json:"device_code" binding:"required"`  // 设备唯一识别码
	ProductID   uint   `json:"product_id" binding:"required"`   // 产品ID
	VersionCode string `json:"version_code" binding:"required"` // 产品版本号
}

// HeartbeatCommand 客户端心跳命令对象
// @Description Supply either license_key or an access session in the Authorization header.
type HeartbeatCommand struct {
	LicenseKey string `json:"license_key,omitempty"` // 许可证
	AccessBaseCommand
}

// RegisterCommand 自动绑定命令对象
type RegisterCommand struct {
	LicenseKey     string `json:"license_key" binding:"required"` // 许可证
	RequestSession bool   `json:"request_session"`                // 是否申请短期接入会话
	AccessBaseCommand
}
