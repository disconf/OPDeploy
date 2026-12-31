package model

import "time"

// 单向状态机（冻结口径，与 PRD v4.0 3.3 对齐）
const (
	StageDraft      = "DRAFT"        // 需求解析中
	StageGenerated  = "GENERATED"    // 产物已生成
	StageGatePassed = "GATE_PASSED"  // 6 项门禁通过
	StageConfirmed  = "CONFIRMED"    // 人工逐文件核对完成
	StageRunning    = "RUNNING"      // Ansible 执行中
	StageVerifying  = "VERIFYING"    // 业务探针校验中
	StageSuccess    = "SUCCESS"      // 退出码 0 且探针通过
	StageFailed     = "FAILED"       // 任一通道失败
	StageRolledBack = "ROLLED_BACK"  // 配置变更失败并回滚
)

// 角色（冻结口径）
const (
	RoleAdmin   = "admin"
	RoleEngineer = "engineer"
	RoleAuditor = "auditor"
)

// 环境
const (
	EnvStaging = "staging"
	EnvProd    = "prod"
)

// Template 用户自定义部署模板：任意服务/集群的文件集合与参数声明，平台不预置服务蓝图
type Template struct {
	ID           uint      `gorm:"primaryKey" json:"id"`
	Name         string    `gorm:"size:64;uniqueIndex" json:"name"`
	Service      string    `gorm:"size:64" json:"service"`
	Architecture string    `gorm:"size:32" json:"architecture"` // standalone | cluster | custom
	Description  string    `gorm:"size:255" json:"description"`
	ParamsJSON   string    `gorm:"type:text" json:"-"`       // []template.ParamField
	NodesJSON    string    `gorm:"type:text" json:"-"`       // []compiler.Node
	FilesJSON    string    `gorm:"type:longtext" json:"-"`   // map[string]string
	Source       string    `gorm:"size:16" json:"source"`    // manual | ai | starter
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// LLMSetting 运行时大模型配置（DB 优先于 .env，支持界面即时生效）
type LLMSetting struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	BaseURL   string    `gorm:"size:255" json:"base_url"`
	APIKey    string    `gorm:"size:255" json:"-"`
	HasAPIKey bool      `gorm:"-" json:"has_api_key"`
	Model     string    `gorm:"size:64" json:"model"`
	DiagModel string    `gorm:"size:64" json:"diag_model"`
	Mode      string    `gorm:"size:16" json:"mode"` // single | routing
	UpdatedAt time.Time `json:"updated_at"`
}

// Workspace 产物工作区：按服务/集群独立隔离对话、产物与执行记录，仅允许手动删除
type Workspace struct {
	ID           uint      `gorm:"primaryKey" json:"id"`
	Name         string    `gorm:"size:64;uniqueIndex" json:"name"`
	Service      string    `gorm:"size:64" json:"service"`
	Architecture string    `gorm:"size:32" json:"architecture"` // standalone | cluster | custom
	Description  string    `gorm:"size:255" json:"description"`
	TemplateID   uint      `json:"template_id"`
	NodesJSON    string    `gorm:"type:text" json:"-"` // []compiler.Node
	ParamsJSON   string    `gorm:"type:text" json:"-"` // map[string]string
	EnvJSON      string    `gorm:"type:longtext" json:"-"` // probe.EnvSnapshot 最近一次只读环境采集
	LatestPlanID uint      `json:"latest_plan_id"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// ChatMessage 工作区对话消息
type ChatMessage struct {
	ID          uint      `gorm:"primaryKey" json:"id"`
	WorkspaceID uint      `gorm:"index" json:"workspace_id"`
	Role        string    `gorm:"size:16" json:"role"` // user | agent
	Text        string    `gorm:"type:longtext" json:"text"`
	CreatedAt   time.Time `json:"created_at"`
}

// Plan 一次对话实施单
type Plan struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	WorkspaceID uint    `gorm:"index" json:"workspace_id"`
	SessionID string    `gorm:"size:64;index" json:"session_id"`
	Prompt    string    `gorm:"type:text" json:"prompt"`
	Env       string    `gorm:"size:16" json:"env"`
	Role      string    `gorm:"size:16" json:"role"`
	Stage     string    `gorm:"size:24" json:"stage"`
	SlotsJSON string    `gorm:"type:text" json:"-"`
	FilesJSON string    `gorm:"type:text" json:"-"`
	GateJSON  string    `gorm:"type:text" json:"-"`
	EnvJSON   string    `gorm:"type:longtext" json:"-"` // 生成时的环境事实快照，便于审计追溯
	Reviewed  bool      `json:"reviewed"`
	DryRun    bool      `json:"dry_run"`
	// AllowCleanup 用户显式确认后，产物才允许包含卸载/停服/删除已有服务的任务（G7）。
	AllowCleanup bool   `json:"allow_cleanup"`
	TaskID       string `gorm:"size:64" json:"task_id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Task Ansible 执行任务
type Task struct {
	ID         uint      `gorm:"primaryKey" json:"id"`
	TaskID     string    `gorm:"size:64;uniqueIndex" json:"task_id"`
	PlanID     uint      `gorm:"index" json:"plan_id"`
	Target     string    `gorm:"size:128" json:"target"`
	Env        string    `gorm:"size:16" json:"env"`
	Status     string    `gorm:"size:24" json:"status"`
	ExitCode   int       `json:"exit_code"`
	ProbeOK    bool      `json:"probe_ok"`
	AnsibleRC  int       `json:"ansible_rc"`
	ErrorText  string    `gorm:"type:text" json:"error_text"`
	LogsJSON   string    `gorm:"type:longtext" json:"-"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// Service 应用服务列表
type Service struct {
	ID           uint      `gorm:"primaryKey" json:"id"`
	InstanceID   string    `gorm:"size:128;uniqueIndex" json:"instance_id"`
	Name         string    `gorm:"size:64" json:"name"`
	Version      string    `gorm:"size:64" json:"version"`
	Target       string    `gorm:"size:128" json:"target"`
	Mode         string    `gorm:"size:32" json:"mode"`
	Arch         string    `gorm:"size:32" json:"arch"`
	OS           string    `gorm:"size:64" json:"os"`
	InstallPath  string    `gorm:"size:255" json:"install_path"`
	ConfigPath   string    `gorm:"size:255" json:"config_path"`
	LogPath      string    `gorm:"size:255" json:"log_path"`
	Ports        string    `gorm:"size:128" json:"ports"`
	Status       string    `gorm:"size:32" json:"status"`
	ConfigVer    int       `json:"config_ver"`
	ConfigText   string    `gorm:"type:longtext" json:"-"`
	BundleID     string    `gorm:"size:64" json:"bundle_id"`
	// CMDB 服务档案：启停命令、配置文件清单、部署任务与最近一次操作
	StartCmd        string     `gorm:"size:255" json:"start_cmd"`
	StopCmd         string     `gorm:"size:255" json:"stop_cmd"`
	RestartCmd      string     `gorm:"size:255" json:"restart_cmd"`
	StatusCmd       string     `gorm:"size:255" json:"status_cmd"`
	ConfigFiles     string     `gorm:"type:text" json:"config_files"`
	TaskID          string     `gorm:"size:64" json:"task_id"`
	WorkspaceID     uint       `json:"workspace_id"`
	LastAction      string     `gorm:"size:32" json:"last_action"`
	LastActionAt    *time.Time `json:"last_action_at"`
	LastActionBy    string     `gorm:"size:32" json:"last_action_by"`
	LastActionOutput string    `gorm:"type:text" json:"-"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Bundle 应用部署包（成功即打包）
type Bundle struct {
	ID         uint      `gorm:"primaryKey" json:"id"`
	BundleID   string    `gorm:"size:64;uniqueIndex" json:"bundle_id"`
	Name       string    `gorm:"size:64" json:"name"`
	Version    string    `gorm:"size:64" json:"version"`
	Mode       string    `gorm:"size:32" json:"mode"`
	AdaptInfo  string    `gorm:"size:255" json:"adapt_info"`
	FilesJSON  string    `gorm:"type:longtext" json:"-"`
	Manifest   string    `gorm:"type:text" json:"-"`
	SHA256     string    `gorm:"size:64" json:"sha256"`
	TaskID     string    `gorm:"size:64" json:"task_id"`
	CreatedAt  time.Time `json:"created_at"`
}

// Artifact 软件仓库制品（catalog.json 同步入 MySQL）
type Artifact struct {
	ID         uint      `gorm:"primaryKey" json:"id"`
	Name       string    `gorm:"size:128" json:"name"`
	Version    string    `gorm:"size:64" json:"version"`
	Arch       string    `gorm:"size:32" json:"arch"`
	OS         string    `gorm:"size:64" json:"os"`
	Kind       string    `gorm:"size:32" json:"kind"`       // pkg | source | image | chart | bundle
	Format     string    `gorm:"size:24" json:"format"`     // rpm | deb | tar.gz | image | chart | bundle
	Path       string    `gorm:"size:255" json:"path"`      // 相对仓库根路径，兼容旧 /opt/opdeploy-repo 前缀
	FileSize   int64     `json:"file_size"`
	SHA256     string    `gorm:"size:64" json:"sha256"`
	Source     string    `gorm:"size:255" json:"source"`    // upload | url | public_backfill | 原始下载 URL
	UploadMode string    `gorm:"size:16" json:"upload_mode"` // upload | url | manual
	VerifiedAt time.Time `json:"verified_at"`
}

// Host 资源池（Excel / 网段扫描 / CMDB 三源，按 IP 去重）
type Host struct {
	ID       uint   `gorm:"primaryKey" json:"id"`
	IP       string `gorm:"size:64;uniqueIndex" json:"ip"`
	Name     string `gorm:"size:64" json:"name"`
	Arch     string `gorm:"size:32" json:"arch"`
	CPU      int    `json:"cpu"`
	MemGB    int    `json:"mem_gb"`
	DiskGB   int    `json:"disk_gb"`
	NicMbps  int    `json:"nic_mbps"`
	OS       string `gorm:"size:64" json:"os"`
	Source   string `gorm:"size:32" json:"source"`
	CredRef  string `gorm:"size:128" json:"cred_ref"` // Vault 引用名，禁止明文口令
}

// Certificate SSL 证书双模式
type Certificate struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	Domain    string    `gorm:"size:128" json:"domain"`
	Mode      string    `gorm:"size:24" json:"mode"` // managed | external
	CertPath  string    `gorm:"size:255" json:"cert_path"`
	KeyPath   string    `gorm:"size:255" json:"key_path"`
	Encrypted bool      `json:"encrypted"`
	CreatedAt time.Time `json:"created_at"`
}

// AuditLog 审计日志（严禁明文凭据）
type AuditLog struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	Action    string    `gorm:"size:64" json:"action"`
	Target    string    `gorm:"size:128" json:"target"`
	Role      string    `gorm:"size:16" json:"role"`
	Env       string    `gorm:"size:16" json:"env"`
	Result    string    `gorm:"size:64" json:"result"`
	Detail    string    `gorm:"type:text" json:"detail"`
	CreatedAt time.Time `json:"created_at"`
}
