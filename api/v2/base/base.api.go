package base

import (
	"context"
	"errors"
	"runtime"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"sealdice-core/api/v2/middleware"
	"sealdice-core/dice"
	"sealdice-core/model/common/request"
	"sealdice-core/model/common/response"
	"sealdice-core/utils/networkhealth"
)

var startTime = time.Now()

// BaseService 基础服务，封装dice依赖
type BaseService struct {
	dice          *dice.Dice
	dm            *dice.DiceManager
	networkHealth func() networkhealth.Result
}

// NewBaseService 创建新的基础服务实例
// 特殊增加dm降低封装层 - 或许应该传入dm获取dice才是正道。
func NewBaseService(dm *dice.DiceManager) *BaseService {
	return &BaseService{
		dice:          dm.GetDice(),
		dm:            dm,
		networkHealth: networkhealth.Run,
	}
}

func (s *BaseService) RegisterRoutes(grp *huma.Group) {
	huma.Get(grp, "/health", s.Health, func(o *huma.Operation) {
		o.Description = "检查服务是否正常，未登录时仅返回服务状态"
		o.Summary = "检查服务是否正常"
	})
	huma.Get(grp, "/overview", s.Overview, func(o *huma.Operation) {
		o.Description = "获取基础运行概览，未登录时仅返回骰子名称"
		o.Summary = "获取基础运行概览"
	})
	huma.Post(grp, "/login", s.Login, func(o *huma.Operation) {
		o.Description = "登录获取 Token，首次设置 UI 密码时需显式指定 setupPassword"
		o.Summary = "登录获取Token"
	})
	huma.Get(grp, "/login/salt", s.LoginSalt, func(o *huma.Operation) {
		o.Description = "获取登录盐及 UI 登录方式"
		o.Summary = "获取登录盐"
		o.Middlewares = append(o.Middlewares, func(ctx huma.Context, next func(huma.Context)) {
			ctx.SetHeader("Cache-Control", "no-store")
			next(ctx)
		})
	})
	huma.Get(grp, "/security-check", s.SecurityCheck, func(o *huma.Operation) {
		o.Description = "检查安全状态"
		o.Summary = "检查安全状态"
	})
}

func (s *BaseService) RegisterProtectedRoutes(grp *huma.Group) {
	huma.Get(grp, "/network-health", s.NetworkHealth, func(o *huma.Operation) {
		o.Description = "检查网络质量"
		o.Summary = "检查网络质量"
	})
}

func (s *BaseService) Health(_ context.Context, req *middleware.UISessionRequest) (*response.ItemResponse[HealthData], error) {
	if s.dice == nil {
		return nil, huma.Error500InternalServerError("Dice instance is nil,contact administrator")
	}
	data := HealthData{Status: "ok"}
	if s.dm.IsUIAuthorized(req.Token) {
		initialized := s.dice.Parent != nil
		testMode := s.dm.JustForTest
		data.Initialized = &initialized
		data.TestMode = &testMode
	}
	return response.NewItemResponse[HealthData](data), nil
}

func (s *BaseService) Overview(_ context.Context, req *middleware.UISessionRequest) (*response.ItemResponse[OverviewData], error) {
	extraTitle := s.dice.UIExtraTitle()
	if !s.dm.IsUIAuthorized(req.Token) {
		return response.NewItemResponse(OverviewData{ExtraTitle: extraTitle}), nil
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	var versionLatest string
	var versionLatestNote string
	var versionLatestCode int64
	if s.dm.AppVersionOnline != nil {
		versionLatest = s.dm.AppVersionOnline.VersionLatestDetail
		versionLatestNote = s.dm.AppVersionOnline.VersionLatestNote
		versionLatestCode = s.dm.AppVersionOnline.VersionLatestCode
	}

	data := OverviewData{
		AppName: dice.APPNAME,
		// 发布渠道取自校验结论而非 APP_CHANNEL：自编译同样可以注入任意 APP_CHANNEL，
		// 单看它无法区分官方构建。
		AppChannel: string(dice.GetBuildChannel()),
		ExtraTitle: extraTitle,
		Version: &VersionInfo{
			Value:  dice.VERSION.String(),
			Simple: dice.VERSION_MAIN + dice.VERSION_PRERELEASE,
			Code:   dice.VERSION_CODE,
			Detail: VersionDetail{
				Major:         dice.VERSION.Major(),
				Minor:         dice.VERSION.Minor(),
				Patch:         dice.VERSION.Patch(),
				Prerelease:    dice.VERSION.Prerelease(),
				BuildMetaData: dice.VERSION.Metadata(),
			},
			Latest:     versionLatest,
			LatestNote: versionLatestNote,
			LatestCode: versionLatestCode,
		},
		Runtime: &RuntimeInfo{
			Uptime:        int64(time.Since(startTime).Seconds()),
			OS:            runtime.GOOS,
			Arch:          runtime.GOARCH,
			JustForTest:   s.dm.JustForTest,
			ContainerMode: s.dm.ContainerMode,
		},
		Memory: &MemoryInfo{
			Alloc:   m.Alloc,
			Sys:     m.Sys,
			UsedSys: m.Sys - m.HeapReleased,
		},
	}
	return response.NewItemResponse[OverviewData](data), nil
}

// Login 用户登录
func (s *BaseService) Login(_ context.Context, req *LoginReq) (*response.ItemResponse[LoginResponse], error) {
	token, err := s.dm.LoginUI(req.Body.Password, req.Body.SetupPassword)
	switch {
	case err == nil:
		return response.NewItemResponse(LoginResponse{Token: token}), nil
	case errors.Is(err, dice.ErrUISetupRequired):
		return nil, huma.Error403Forbidden(err.Error())
	case errors.Is(err, dice.ErrUISetupUnavailable):
		return nil, huma.Error409Conflict(err.Error())
	case errors.Is(err, dice.ErrUIPasswordInvalid):
		return nil, huma.Error400BadRequest(err.Error())
	case errors.Is(err, dice.ErrUIPasswordMismatch):
		return nil, huma.Error401Unauthorized(err.Error())
	default:
		return nil, huma.Error500InternalServerError("登录失败，请检查配置文件能否写入")
	}
}

func (s *BaseService) LoginSalt(_ context.Context, _ *request.Empty) (*response.ItemResponse[LoginSaltResponse], error) {
	return response.NewItemResponse[LoginSaltResponse](LoginSaltResponse{
		Salt: s.dm.UIPasswordSalt,
		Mode: s.dm.UILoginMode(),
	}), nil
}

// SecurityCheck 安全配置检查
func (s *BaseService) SecurityCheck(_ context.Context, _ *struct{}) (*response.ItemResponse[bool], error) {
	return response.NewItemResponse(s.dm.UILoginMode() != dice.UILoginSetup), nil
}

// 私以为这应该是个WebSocket接口 准备使用Melody进行改造 先不放在这里
// func (s *BaseService) GetDiceLogItems(_ context.Context, req *request.RequestWrapper[]) (*response.ItemResponse[bool], error) {
//}
