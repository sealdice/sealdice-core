package middleware

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/labstack/echo/v4"

	"sealdice-core/dice"
)

func TokenFromHTTPRequest(r *http.Request) string {
	token := r.Header.Get("Authorization")
	if token != "" && strings.HasPrefix(token, "Bearer ") {
		token = token[7:]
	}
	if token == "" {
		token = r.Header.Get("Token")
	}
	if token == "" {
		token = r.URL.Query().Get("token")
	}
	return token
}

func TokenFromHumaContext(ctx huma.Context) string {
	token := ctx.Header("Authorization")
	if token != "" && strings.HasPrefix(token, "Bearer ") {
		token = token[7:]
	}
	if token == "" {
		token = ctx.Header("token")
	}
	if token == "" {
		token = ctx.Query("token")
	}
	return token
}

func TokenFromEchoContext(c echo.Context) string {
	return TokenFromHTTPRequest(c.Request())
}

// UISessionRequest 用于按登录状态返回不同内容或需要跟踪令牌失效的接口。
type UISessionRequest struct {
	Token string `json:"-"`
}

func (r *UISessionRequest) Resolve(ctx huma.Context) []error {
	ctx.SetHeader("Cache-Control", "no-store")
	r.Token = TokenFromHumaContext(ctx)
	return nil
}

func IsAuthorized(d *dice.Dice, token string) bool {
	return d != nil && d.Parent != nil && d.Parent.IsUIAuthorized(token)
}

// EchoAuthMiddleware 是给非 huma 的原始 Echo 路由（如 tus 上传网关）用的鉴权中间件，
// 复用与 huma 相同的 token 解析与校验逻辑。
func EchoAuthMiddleware(d *dice.Dice) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if c.Request().Method == http.MethodOptions {
				return next(c)
			}
			if IsAuthorized(d, TokenFromEchoContext(c)) {
				return next(c)
			}
			return echo.NewHTTPError(http.StatusUnauthorized, "unauthorized")
		}
	}
}

func AuthMiddleware(api huma.API, d *dice.Dice) func(ctx huma.Context, next func(huma.Context)) {
	return func(ctx huma.Context, next func(huma.Context)) {
		if IsAuthorized(d, TokenFromHumaContext(ctx)) {
			next(ctx)
			return
		}
		_ = huma.WriteErr(api, ctx, 401, "unauthorized")
	}
}

func WriteProtectedMiddleware(api huma.API, d *dice.Dice) func(ctx huma.Context, next func(huma.Context)) {
	return func(ctx huma.Context, next func(huma.Context)) {
		if !IsAuthorized(d, TokenFromHumaContext(ctx)) {
			_ = huma.WriteErr(api, ctx, 401, "unauthorized")
			return
		}
		if d.Parent.JustForTest {
			ctx.SetHeader("Content-Type", "application/json; charset=utf-8")
			ctx.SetStatus(http.StatusForbidden)
			_ = json.NewEncoder(ctx.BodyWriter()).Encode(map[string]any{
				"code":     "TEST_MODE_BLOCKED",
				"message":  "展示模式不支持该操作",
				"detail":   "展示模式不支持该操作",
				"testMode": true,
			})
			return
		}
		next(ctx)
	}
}
