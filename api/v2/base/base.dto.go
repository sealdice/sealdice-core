package base

type LoginRequest struct {
	Password      string `json:"password" doc:"UI 密码摘要"`
	SetupPassword bool   `json:"setupPassword,omitempty" doc:"仅首次设置密码时传 true"`
}

type HealthData struct {
	Status      string `json:"status" example:"ok" doc:"系统状态"`
	TestMode    *bool  `json:"testMode,omitempty" example:"false" doc:"是否为测试模式"`
	Initialized *bool  `json:"initialized,omitempty" example:"true" doc:"骰子实例是否已初始化"`
}

type NetworkHealthTarget struct {
	Target     string `json:"target" doc:"检测目标标识"`
	Name       string `json:"name" doc:"检测目标名称"`
	Label      string `json:"label" doc:"检测目标展示标签"`
	OK         bool   `json:"ok" doc:"是否可连接"`
	DurationMs int64  `json:"durationMs" doc:"探测延迟毫秒"`
}

type NetworkHealthData struct {
	Total     int                   `json:"total" doc:"检测目标总数"`
	OK        []string              `json:"ok" doc:"可连接目标列表"`
	Targets   []NetworkHealthTarget `json:"targets" doc:"逐目标检测结果"`
	Timestamp int64                 `json:"timestamp" doc:"检测完成时间"`
}

type LoginResponse struct {
	Token string `json:"token"`
}

type LoginSaltResponse struct {
	Salt string `json:"salt"`
	Mode string `json:"mode" enum:"setup,password,passwordless" doc:"首次设置密码、密码登录或免密登录"`
}

type VersionDetail struct {
	Major         uint64 `json:"major"`
	Minor         uint64 `json:"minor"`
	Patch         uint64 `json:"patch"`
	Prerelease    string `json:"prerelease"`
	BuildMetaData string `json:"buildMetaData"`
}

type VersionInfo struct {
	Value      string        `json:"value"`
	Simple     string        `json:"simple"`
	Code       int64         `json:"code"`
	Detail     VersionDetail `json:"detail"`
	Latest     string        `json:"latest"`
	LatestNote string        `json:"latestNote"`
	LatestCode int64         `json:"latestCode"`
}

type RuntimeInfo struct {
	Uptime        int64  `json:"uptime"`
	OS            string `json:"OS"`
	Arch          string `json:"arch"`
	JustForTest   bool   `json:"justForTest"`
	ContainerMode bool   `json:"containerMode"`
}

type MemoryInfo struct {
	Alloc   uint64 `json:"alloc"`
	Sys     uint64 `json:"sys"`
	UsedSys uint64 `json:"usedSys"`
}

type OverviewData struct {
	AppName string `json:"appName,omitempty"`
	// AppChannel 发布渠道，取值 stable/dev/self-built/unknown。
	// 由构建声明的渠道与官方构建校验结果共同得出，不等于构建注入的 APP_CHANNEL。
	AppChannel string       `json:"appChannel,omitempty" enum:"stable,dev,self-built,unknown" doc:"发布渠道"`
	ExtraTitle string       `json:"extraTitle" doc:"骰子名称"`
	Version    *VersionInfo `json:"version,omitempty"`
	Runtime    *RuntimeInfo `json:"runtime,omitempty"`
	Memory     *MemoryInfo  `json:"memory,omitempty"`
}

type LoginReq struct {
	Body LoginRequest
}
