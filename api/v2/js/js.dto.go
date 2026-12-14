package js

import (
	"github.com/danielgtaylor/huma/v2"

	"sealdice-core/dice"
	"sealdice-core/model/common/response"
)

// --- core query / path types ---

type ListQuery struct {
	Page      int    `query:"page"`
	PageSize  int    `query:"pageSize"`
	Keyword   string `query:"keyword"`
	SortBy    string `query:"sortBy"`
	SortOrder string `query:"sortOrder"`
}

type NamePath struct {
	Name string `path:"name"`
}

type DataListQuery struct {
	Page     int    `query:"page"`
	PageSize int    `query:"pageSize"`
	Keyword  string `query:"keyword"`
}

type DataGetQuery struct {
	Key string `query:"key"`
}

// --- request bodies ---

type JsFilenameReqBody struct {
	Filename string `json:"filename"`
}

type FilenameReq struct {
	Body JsFilenameReqBody `json:"body"`
}

type JsNameReqBody struct {
	Name string `json:"name"`
}

type NameReq struct {
	Body JsNameReqBody `json:"body"`
}

type JsExecuteReqBody struct {
	Value string `json:"value"`
}

type ExecuteReq struct {
	Body JsExecuteReqBody `json:"body"`
}

type JsCheckCronReqBody struct {
	Expr string `json:"expr"`
}

type CheckCronReq struct {
	Body JsCheckCronReqBody `json:"body"`
}

type JsCheckUpdateReqBody struct {
	Filename string `json:"filename"`
}

type CheckUpdateReq struct {
	Body JsCheckUpdateReqBody `json:"body"`
}

type JsUpdateReqBody struct {
	Filename     string `json:"filename"`
	TempFileName string `json:"tempFileName"`
}

type UpdateReq struct {
	Body JsUpdateReqBody `json:"body"`
}

type JsDataSetReqBody struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type DataSetReq struct {
	Body JsDataSetReqBody `json:"body"`
}

type JsDataDeleteReqBody struct {
	Keys []string `json:"keys"`
}

type DataDeleteReq struct {
	Body JsDataDeleteReqBody `json:"body"`
}

type JsDeleteDeadConfigsReqBody struct {
	Names []string `json:"names"`
}

type DeleteDeadConfigsReq struct {
	Body JsDeleteDeadConfigsReqBody `json:"body"`
}

// --- config request types ---

type JsSetConfigsReqBody struct {
	Name   string                 `json:"name"`
	Config map[string]interface{} `json:"config"`
}

type SetConfigsReq struct {
	Body JsSetConfigsReqBody `json:"body"`
}

type JsResetConfigReqBody struct {
	Name string   `json:"name"`
	Keys []string `json:"keys"`
}

type ResetConfigReq struct {
	Body JsResetConfigReqBody `json:"body"`
}

// --- config request types ---

// --- response types ---

type JsListResp struct {
	Success  bool     `json:"success"`
	Data     []JsInfo `json:"data"`
	Total    int      `json:"total"`
	Page     int      `json:"page"`
	PageSize int      `json:"pageSize"`
}

type JsInfo struct {
	dice.JsScriptInfo
	HasConfig      bool `json:"hasConfig"`
	BuiltinUpdated bool `json:"builtinUpdated"`
}

type JsStatusResp struct {
	Status bool `json:"status"`
}

type JsExecuteResp struct {
	Ret     interface{} `json:"ret,omitempty"`
	Outputs []string    `json:"outputs"`
	Err     string      `json:"err,omitempty"`
}

type JsCheckUpdateResp struct {
	Success      bool   `json:"success"`
	Old          string `json:"old,omitempty"`
	New          string `json:"new,omitempty"`
	Format       string `json:"format,omitempty"`
	Filename     string `json:"filename,omitempty"`
	TempFileName string `json:"tempFileName,omitempty"`
	Err          string `json:"err,omitempty"`
}

type JsCheckCronResp struct {
	Valid bool `json:"valid"`
}

type JsUpdateResp struct {
	Success bool `json:"success"`
}

type JsSimpleResult struct {
	Success  bool `json:"success"`
	TestMode bool `json:"testMode,omitempty"`
}

type JsReloadScriptDTO struct {
	ExecID      string `json:"execId"`
	Name        string `json:"name"`
	Author      string `json:"author"`
	Filename    string `json:"filename"`
	DisplayFile string `json:"displayFile"`
	StartedAt   int64  `json:"startedAt"`
	ElapsedMs   int64  `json:"elapsedMs"`
}

type JsSkippedScriptDTO struct {
	Name     string `json:"name"`
	Author   string `json:"author"`
	Filename string `json:"filename"`
	Reason   string `json:"reason"`
}

type JsReloadStatusResp struct {
	State                string               `json:"state"`
	OpID                 string               `json:"opId"`
	Trigger              string               `json:"trigger"`
	LoopVersion          int64                `json:"loopVersion"`
	StartedAt            int64                `json:"startedAt"`
	FinishedAt           int64                `json:"finishedAt"`
	ElapsedMs            int64                `json:"elapsedMs"`
	TotalScripts         int                  `json:"totalScripts"`
	LoadedScripts        int                  `json:"loadedScripts"`
	CurrentIndex         int                  `json:"currentIndex"`
	CurrentScript        *JsReloadScriptDTO   `json:"currentScript,omitempty"`
	InterruptedScript    *JsReloadScriptDTO   `json:"interruptedScript,omitempty"`
	InterruptRequested   bool                 `json:"interruptRequested"`
	InterruptRequestedAt int64                `json:"interruptRequestedAt"`
	RuntimeActive        bool                 `json:"runtimeActive"`
	KeepStopped          bool                 `json:"keepStopped"`
	SkippedScripts       []JsSkippedScriptDTO `json:"skippedScripts"`
	Message              string               `json:"message"`
	Error                string               `json:"error,omitempty"`
}

type JsReloadResp struct {
	Success           bool                 `json:"success"`
	TestMode          bool                 `json:"testMode,omitempty"`
	State             string               `json:"state,omitempty"`
	Interrupted       bool                 `json:"interrupted,omitempty"`
	OpID              string               `json:"opId,omitempty"`
	Message           string               `json:"message,omitempty"`
	InterruptedScript *JsReloadScriptDTO   `json:"interruptedScript,omitempty"`
	SkippedScripts    []JsSkippedScriptDTO `json:"skippedScripts,omitempty"`
}

type JsReloadInterruptReqBody struct {
	OpID        string `json:"opId"`
	ExecID      string `json:"execId,omitempty"`
	LoopVersion int64  `json:"loopVersion,omitempty"`
}

type ReloadInterruptReq struct {
	Body JsReloadInterruptReqBody `json:"body"`
}

type JsReloadInterruptResp struct {
	Accepted         bool               `json:"accepted"`
	AlreadyRequested bool               `json:"alreadyRequested,omitempty"`
	TestMode         bool               `json:"testMode,omitempty"`
	Message          string             `json:"message,omitempty"`
	Status           JsReloadStatusResp `json:"status"`
}

type JsReloadRecoverReqBody struct {
	Mode        string   `json:"mode"`
	SkipScripts []string `json:"skipScripts,omitempty"`
}

type ReloadRecoverReq struct {
	Body JsReloadRecoverReqBody `json:"body"`
}

// --- KV data types ---

type DataKV struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	IsJSON bool   `json:"isJson"`
}

type DataListResp struct {
	Keys     []DataKV `json:"keys"`
	Total    int      `json:"total"`
	Page     int      `json:"page"`
	PageSize int      `json:"pageSize"`
}

type DataInfoResp struct {
	KeyCount  int   `json:"keyCount"`
	FileSize  int64 `json:"fileSize"`
	CanShrink bool  `json:"canShrink"`
}

// --- dead config types ---

type DeadConfig struct {
	Name     string `json:"name"`
	FileSize int64  `json:"fileSize"`
}

type DeadConfigsResp struct {
	Configs []DeadConfig `json:"configs"`
}

// --- upload form type ---

type UploadForm struct {
	File huma.FormFile `form:"file" required:"true"`
}

type UploadReq struct {
	RawBody huma.MultipartFormFiles[UploadForm]
}

type JsUploadResp struct {
	Success  bool `json:"success"`
	TestMode bool `json:"testMode,omitempty"`
}

// --- config map types ---

type PluginConfigMap map[string]*APIPluginConfig

type APIPluginConfig struct {
	PluginName        string             `json:"pluginName"`
	Configs           []*dice.ConfigItem `json:"configs"`
	OrderedConfigKeys []string           `json:"orderedConfigKeys"`
}

// ---- Huma Typedefs ----

type ListItemResponse = response.ItemResponse[JsListResp]
type StatusItemResponse = response.ItemResponse[JsStatusResp]
type ExecuteItemResponse = response.ItemResponse[JsExecuteResp]
type CheckCronItemResponse = response.ItemResponse[JsCheckCronResp]
type CheckUpdateItemResponse = response.ItemResponse[JsCheckUpdateResp]
type UpdateItemResponse = response.ItemResponse[JsUpdateResp]
type SimpleItemResponse = response.ItemResponse[JsSimpleResult]
type ReloadItemResponse = response.ItemResponse[JsReloadResp]
type ReloadStatusItemResponse = response.ItemResponse[JsReloadStatusResp]
type ReloadInterruptItemResponse = response.ItemResponse[JsReloadInterruptResp]
type DataListItemResponse = response.ItemResponse[DataListResp]
type DataValueItemResponse = response.ItemResponse[DataKV]
type DataInfoItemResponse = response.ItemResponse[DataInfoResp]
type DeadConfigsItemResponse = response.ItemResponse[DeadConfigsResp]
type ConfigMapItemResponse = response.ItemResponse[PluginConfigMap]
