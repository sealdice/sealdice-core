package dice

import (
	"crypto/pbkdf2"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strconv"
	"time"

	nanoid "github.com/matoous/go-nanoid/v2"
)

const (
	UILoginSetup        = "setup"
	UILoginPassword     = "password"
	UILoginPasswordless = "passwordless"
)

var (
	ErrUISetupRequired    = errors.New("请先设置 UI 密码")
	ErrUISetupUnavailable = errors.New("当前无需设置初始密码，请重新登录")
	ErrUIPasswordInvalid  = errors.New("请设置有效的非空 UI 密码")
	ErrUIPasswordMismatch = errors.New("UI 密码错误")
)

// UIExtraTitle 是两版 UI 在登录前都可以读取的骰子名称。模板暂不可用时返回空名称。
func (d *Dice) UIExtraTitle() string {
	if d == nil || d.ImSession == nil {
		return ""
	}
	defer func() { _ = recover() }()
	return DiceFormatTmpl(&MsgContext{Dice: d, Session: d.ImSession}, "核心:骰子名字")
}

func (dm *DiceManager) UILoginMode() string {
	dm.uiAuthMu.RLock()
	defer dm.uiAuthMu.RUnlock()
	return dm.uiLoginModeLocked()
}

func (dm *DiceManager) uiLoginModeLocked() string {
	if dm.UIPasswordHash != "" {
		return UILoginPassword
	}
	if dm.SkipUIPasswordCheck {
		return UILoginPasswordless
	}
	return UILoginSetup
}

func (dm *DiceManager) IsUIAuthorized(token string) bool {
	dm.uiAuthMu.RLock()
	defer dm.uiAuthMu.RUnlock()
	return dm.isUIAuthorizedLocked(token)
}

func (dm *DiceManager) isUIAuthorizedLocked(token string) bool {
	if token == "" || dm.uiLoginModeLocked() == UILoginSetup {
		return false
	}
	allowed, _ := dm.AccessTokens.Load(token)
	return allowed
}

// WatchUISession 让已建立的实时连接在改密时一并失效。校验和订阅之间不能错过改密。
func (dm *DiceManager) WatchUISession(token string) <-chan struct{} {
	dm.uiAuthMu.Lock()
	defer dm.uiAuthMu.Unlock()
	if !dm.isUIAuthorizedLocked(token) {
		return nil
	}
	if dm.uiSessionsRevoked == nil {
		dm.uiSessionsRevoked = make(chan struct{})
	}
	return dm.uiSessionsRevoked
}

func (dm *DiceManager) replaceUIPasswordLocked(hash string) {
	dm.UIPasswordHash = hash
	dm.AccessTokens.m.Clear()
	if dm.uiSessionsRevoked != nil {
		close(dm.uiSessionsRevoked)
		dm.uiSessionsRevoked = nil
	}
}

// 两版 UI 都发送 v01 + 盐 + 三字节迭代次数 + PBKDF2-SHA512 派生值。
// 仅校验新密码，保留已有密码的登录兼容性。空字符串也能派生出非空摘要。
func (dm *DiceManager) validNewUIPassword(hash string) bool {
	const iterations, keyLen = 1000, 32
	prefix := "v01" + dm.UIPasswordSalt + "\x00\x03\xe8" // 1000，三字节大端序
	if len(hash) != base64.StdEncoding.EncodedLen(len(prefix)+keyLen) {
		return false
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(hash)
	if err != nil || len(raw) != len(prefix)+keyLen || string(raw[:len(prefix)]) != prefix {
		return false
	}
	empty, err := pbkdf2.Key(sha512.New, "", []byte(dm.UIPasswordSalt), iterations, keyLen)
	return err == nil && subtle.ConstantTimeCompare(raw[len(prefix):], empty) != 1
}

// LoginUI 只有显式的首次设置请求可写入初始密码。两版 API 共用检查、落盘和发放令牌的临界区。
func (dm *DiceManager) LoginUI(hash string, setupPassword bool) (string, error) {
	dm.uiAuthMu.Lock()
	defer dm.uiAuthMu.Unlock()

	mode := dm.uiLoginModeLocked()
	switch {
	case setupPassword && mode != UILoginSetup:
		return "", ErrUISetupUnavailable
	case !setupPassword && mode == UILoginSetup:
		return "", ErrUISetupRequired
	case setupPassword && !dm.validNewUIPassword(hash):
		return "", ErrUIPasswordInvalid
	case mode == UILoginPassword && subtle.ConstantTimeCompare([]byte(dm.UIPasswordHash), []byte(hash)) != 1:
		return "", ErrUIPasswordMismatch
	}

	token, err := nanoid.New(64)
	if err != nil {
		return "", err
	}
	token += ":" + strconv.FormatInt(time.Now().Unix(), 16)
	dc := dm.configLocked()
	if setupPassword {
		dc.UIPasswordHash = hash
		dc.AccessTokens = nil
	}
	dc.AccessTokens = append(dc.AccessTokens, token)
	if err := dc.save(); err != nil {
		return "", err
	}
	if setupPassword {
		dm.replaceUIPasswordLocked(hash)
	}
	dm.AccessTokens.Store(token, true)
	return token, nil
}

// UISettingsPatch 包含基本设置中需要一起写入 dice.yaml 的字段。
type UISettingsPatch struct {
	PasswordHash string
	ServeAddress *string
	TrayTooltip  *string
}

// SaveUISettings 先保存候选配置，成功后再应用设置并撤销旧会话。
func (dm *DiceManager) SaveUISettings(patch UISettingsPatch) error {
	changePassword := patch.PasswordHash != "" && patch.PasswordHash != "------"
	if !changePassword && patch.ServeAddress == nil && patch.TrayTooltip == nil {
		return nil
	}
	if changePassword && !dm.validNewUIPassword(patch.PasswordHash) {
		return ErrUIPasswordInvalid
	}
	dm.uiAuthMu.Lock()
	defer dm.uiAuthMu.Unlock()
	dc := dm.configLocked()
	if changePassword {
		dc.UIPasswordHash = patch.PasswordHash
		dc.AccessTokens = []string{}
	}
	if patch.ServeAddress != nil {
		dc.ServeAddress = *patch.ServeAddress
	}
	if patch.TrayTooltip != nil {
		dc.TrayTooltip = NormalizeTrayTooltipPrefix(*patch.TrayTooltip)
	}
	if err := dc.save(); err != nil {
		return err
	}
	if patch.ServeAddress != nil {
		dm.ServeAddress = dc.ServeAddress
	}
	if patch.TrayTooltip != nil {
		dm.SetTrayTooltip(dc.TrayTooltip)
	}
	if changePassword {
		dm.replaceUIPasswordLocked(dc.UIPasswordHash)
	}
	return nil
}
