package v2_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	apiv2 "sealdice-core/api/v2"
	storym "sealdice-core/api/v2/story"
)

func TestBuildOpenAPIIncludesCurrentV2Routes(t *testing.T) {
	spec := apiv2.BuildOpenAPI()
	if spec == nil {
		t.Fatal("expected OpenAPI spec")
	}

	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal OpenAPI spec: %v", err)
	}
	if !json.Valid(data) {
		t.Fatal("OpenAPI spec is not valid JSON")
	}

	for _, path := range []string{
		"/sd-api/v2/base/health",
		"/sd-api/v2/base/login",
		"/sd-api/v2/base/network-health",
		"/sd-api/v2/realtime/sse",
		"/sd-api/v2/base-setting/value",
		"/sd-api/v2/base-setting/mail-test",
		"/sd-api/v2/base-setting/upgrade",
		"/sd-api/v2/backup/list",
		"/sd-api/v2/group/list",
		"/sd-api/v2/group/platforms",
		"/sd-api/v2/ban/list",
		"/sd-api/v2/config/reply",
		"/sd-api/v2/config/advanced",
		"/sd-api/v2/deck/list",
		"/sd-api/v2/deck/reload",
		"/sd-api/v2/deck/upload",
		"/sd-api/v2/deck/delete",
		"/sd-api/v2/deck/check-update",
		"/sd-api/v2/deck/update",
		"/sd-api/v2/story/info",
		"/sd-api/v2/story/logs/page",
		"/sd-api/v2/story/items/page",
		"/sd-api/v2/story/log/export-parquet",
		"/sd-api/v2/story/log",
		"/sd-api/v2/story/upload-log",
		"/sd-api/v2/story/backup/list",
		"/sd-api/v2/story/backup/download",
		"/sd-api/v2/story/backup/batch-delete",
		"/sd-api/v2/story/cleanup/preview",
		"/sd-api/v2/story/cleanup",
		"/sd-api/v2/js/status",
		"/sd-api/v2/js/list",
		"/sd-api/v2/js/reload",
		"/sd-api/v2/js/reload/status",
		"/sd-api/v2/js/reload/interrupt",
		"/sd-api/v2/js/reload/recover",
		"/sd-api/v2/js/shutdown",
		"/sd-api/v2/js/enable",
		"/sd-api/v2/js/disable",
		"/sd-api/v2/js/delete",
		"/sd-api/v2/js/execute",
		"/sd-api/v2/js/record",
		"/sd-api/v2/js/check-update",
		"/sd-api/v2/js/cron/check",
		"/sd-api/v2/js/update",
		"/sd-api/v2/js/upload",
		"/sd-api/v2/js/configs",
		"/sd-api/v2/js/configs/reset",
		"/sd-api/v2/js/dead-configs",
		"/sd-api/v2/js/dead-configs/delete",
		"/sd-api/v2/js/{name}/data",
		"/sd-api/v2/js/{name}/data/list",
		"/sd-api/v2/js/{name}/data/delete",
		"/sd-api/v2/js/{name}/data/shrink",
		"/sd-api/v2/js/{name}/data/info",
		"/sd-api/v2/helpdoc/status",
		"/sd-api/v2/helpdoc/tree",
		"/sd-api/v2/helpdoc/items/page",
		"/sd-api/v2/helpdoc/config",
		"/sd-api/v2/helpdoc/reload",
		"/sd-api/v2/helpdoc/delete",
		"/sd-api/v2/censor/status",
		"/sd-api/v2/censor/config",
		"/sd-api/v2/censor/words",
		"/sd-api/v2/censor/files",
		"/sd-api/v2/censor/logs/page",
		"/sd-api/v2/censor/restart",
		"/sd-api/v2/censor/stop",
		"/sd-api/v2/censor/files/template/toml",
		"/sd-api/v2/censor/files/template/txt",
		"/sd-api/v2/custom-reply/files",
		"/sd-api/v2/custom-reply/files/{filename}",
		"/sd-api/v2/custom-reply/files/{filename}/conditions",
		"/sd-api/v2/custom-reply/files/{filename}/download",
		"/sd-api/v2/custom-reply/files/{filename}/rules",
		"/sd-api/v2/custom-reply/debug-mode",
		"/sd-api/v2/custom-text/",
		"/sd-api/v2/custom-text/{category}",
		"/sd-api/v2/custom-text/{category}/preview-refresh",
		"/sd-api/v2/extension/packages",
		"/sd-api/v2/extension/packages/refresh",
		"/sd-api/v2/extension/asset",
		"/sd-api/v2/extension/config",
		"/sd-api/v2/extension/config-schema",
		"/sd-api/v2/extension/install-url",
		"/sd-api/v2/extension/preview-upload",
		"/sd-api/v2/extension/uninstall",
		"/sd-api/v2/extension/enable",
		"/sd-api/v2/extension/disable",
		"/sd-api/v2/extension/reload",
		"/sd-api/v2/extension/reload-content",
		"/sd-api/v2/extension/reload-all",
		"/sd-api/v2/extension/store/backends",
		"/sd-api/v2/extension/store/recommend",
		"/sd-api/v2/extension/store/page",
		"/sd-api/v2/extension/store/files/{namespace}/{package}/{version}",
		"/sd-api/v2/extension/store/file/{namespace}/{package}/{version}",
		"/sd-api/v2/extension/store/package-info-list",
		"/sd-api/v2/extension/store/preview-download",
		"/sd-api/v2/extension/store/download",
		"/sd-api/v2/extension/store/install-list",
		"/sd-api/v2/imconnection/protocols",
		"/sd-api/v2/imconnection/{id}/enable",
		"/sd-api/v2/imconnection/{id}/workflow",
		"/sd-api/v2/imconnection/{id}/qrcode",
		"/sd-api/v2/imconnection/officialqq/test",
		"/sd-api/v2/imconnection/sign-info",
		"/sd-api/v2/resource/list",
		"/sd-api/v2/resource/delete",
		"/sd-api/v2/resource/download",
		"/sd-api/v2/resource/data",
		"/sd-api/v2/tool-test/split-options",
		"/sd-api/v2/pprof/cmdline",
		"/sd-api/v2/pprof/profile",
		"/sd-api/v2/pprof/trace",
		"/sd-api/v2/pprof/allocs",
		"/sd-api/v2/pprof/block",
		"/sd-api/v2/pprof/goroutine",
		"/sd-api/v2/pprof/heap",
		"/sd-api/v2/pprof/mutex",
		"/sd-api/v2/pprof/threadcreate",
	} {
		if spec.Paths[path] == nil {
			t.Fatalf("expected path %s in OpenAPI spec", path)
		}
	}

	for _, removed := range []string{
		"/sd-api/v2/resource/upload",
		"/sd-api/v2/censor/files/upload",
		"/sd-api/v2/custom-reply/files/upload",
		"/sd-api/v2/extension/install-upload",
	} {
		if spec.Paths[removed] != nil {
			t.Fatalf("expected removed upload path %s to be absent from OpenAPI spec", removed)
		}
	}

	if spec.Paths["/sd-api/v2/realtime/ws"] != nil {
		t.Fatal("expected legacy websocket realtime route to be absent from OpenAPI spec")
	}
}

func TestStoryWriteSchemasDisallowLegacyFields(t *testing.T) {
	spec := apiv2.BuildOpenAPI()
	if spec == nil {
		t.Fatal("expected OpenAPI spec")
	}

	deleteSchemaName := huma.SchemaFromType(spec.Components.Schemas, reflect.TypeOf(storym.DeleteLogReqBody{})).Ref
	uploadSchemaName := huma.SchemaFromType(spec.Components.Schemas, reflect.TypeOf(storym.UploadLogReqBody{})).Ref

	deleteSchema := huma.SchemaFromType(spec.Components.Schemas, reflect.TypeOf(storym.DeleteLogReqBody{}))
	if deleteSchemaName != "" {
		deleteSchema = spec.Components.Schemas.SchemaFromRef(deleteSchemaName)
	}
	if addl, ok := deleteSchema.AdditionalProperties.(bool); !ok || addl {
		t.Fatalf("delete schema additionalProperties = %#v, want false", deleteSchema.AdditionalProperties)
	}

	uploadSchema := huma.SchemaFromType(spec.Components.Schemas, reflect.TypeOf(storym.UploadLogReqBody{}))
	if uploadSchemaName != "" {
		uploadSchema = spec.Components.Schemas.SchemaFromRef(uploadSchemaName)
	}
	if addl, ok := uploadSchema.AdditionalProperties.(bool); !ok || addl {
		t.Fatalf("upload schema additionalProperties = %#v, want false", uploadSchema.AdditionalProperties)
	}
}
