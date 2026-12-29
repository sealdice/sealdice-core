package imconnection_test

import (
	"strings"
	"testing"

	. "sealdice-core/api/v2/imconnection"
	dynamicform "sealdice-core/api/v2/imconnection/dynamic_form"
	"sealdice-core/dice"
	"sealdice-core/logger"
	"sealdice-core/model/common/request"
)

func newTestService(t *testing.T, containerMode bool) (*Service, *dice.Dice) {
	t.Helper()
	d := &dice.Dice{
		Logger: logger.M(),
	}
	d.BaseConfig.Name = "test"
	d.BaseConfig.DataDir = t.TempDir()
	d.ImSession = &dice.IMSession{
		Parent:       d,
		EndPoints:    []*dice.EndPointInfo{},
		ServiceAtNew: new(dice.SyncMap[string, *dice.GroupInfo]),
		PendingQuits: new(dice.SyncMap[string, *dice.PendingQuitInfo]),
	}
	dm := &dice.DiceManager{
		Dice:          d,
		ContainerMode: containerMode,
	}
	d.Parent = dm
	service := NewServiceWithOfficialProbe(dm, false, false, func(appID string, appSecret string) (*dice.OfficialQQAccountProbeResult, error) {
		return &dice.OfficialQQAccountProbeResult{
			UIN:      "202401",
			Nickname: "Test Official",
		}, nil
	})
	return service, d
}

func protocolByKey(tree []*PlatformTreeNode, key string) *ProtocolDefinition {
	for _, platform := range tree {
		for _, method := range platform.Methods {
			for _, item := range method.Protocols {
				if item != nil && item.Key == key {
					return item
				}
			}
		}
	}
	return nil
}

func TestGetProtocolsReturnsCapabilitiesAndContainerAvailability(t *testing.T) {
	svc, _ := newTestService(t, true)

	resp, err := svc.GetProtocols(t.Context(), &request.Empty{})
	if err != nil {
		t.Fatalf("GetProtocols returned error: %v", err)
	}
	items := resp.Body.Item.Items

	lagrange := protocolByKey(items, "lagrange")
	if lagrange == nil {
		t.Fatalf("lagrange protocol missing")
	}
	if lagrange.Available {
		t.Fatalf("lagrange should be unavailable in container mode")
	}
	if !strings.Contains(lagrange.DisabledReason, "容器") {
		t.Fatalf("lagrange disabled reason = %q, want container hint", lagrange.DisabledReason)
	}
	if !lagrange.Capabilities.Workflow || !lagrange.Capabilities.QRCode || !lagrange.Capabilities.SignInfo {
		t.Fatalf("lagrange capabilities should include workflow, qrcode and sign-info")
	}

	gocq := protocolByKey(items, "gocq")
	if gocq == nil || !gocq.Deprecated {
		t.Fatalf("gocq should be listed as deprecated")
	}
	red := protocolByKey(items, "red")
	if red == nil || !red.Deprecated {
		t.Fatalf("red should be listed as deprecated")
	}

	official := protocolByKey(items, "officialqq")
	if official == nil {
		t.Fatalf("officialqq protocol missing")
	}
	if !official.Capabilities.Workflow || !official.Capabilities.QRCode {
		t.Fatalf("officialqq capabilities should include workflow and qrcode")
	}
}

func TestDeprecatedLagrangeKeepsExistingAccountsEditable(t *testing.T) {
	svc, d := newTestService(t, false)
	resp, err := svc.GetProtocols(t.Context(), &request.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	items := resp.Body.Item.Items
	lagrange := protocolByKey(items, "lagrange")
	if lagrange == nil || !lagrange.Deprecated || lagrange.Available || lagrange.Capabilities.Create {
		t.Fatal("Lagrange should be deprecated and unavailable for new accounts")
	}
	milky := protocolByKey(items, "milky-internal")
	if milky == nil || milky.Deprecated || !milky.Available || !milky.Capabilities.Create {
		t.Fatal("built-in Milky should remain available")
	}
	config := map[string]interface{}{"account": "10001", "signServerVersion": "30366", "signServerName": "sealdice"}
	_, err = svc.CreateConnection(t.Context(), &CreateReq{Body: CreateBody{Platform: "lagrange", Config: config}})
	if err == nil || len(d.ImSession.EndPoints) != 0 {
		t.Fatal("new Lagrange account was accepted")
	}

	ep := dice.NewLagrangeConnectInfoItem("10001")
	ep.UserID = dice.FormatDiceIDQQ("10001")
	ep.BindRuntime(d.ImSession)
	d.ImSession.EndPoints = append(d.ImSession.EndPoints, ep)
	if _, err = svc.UpdateConnection(t.Context(), &UpdateReq{ID: ep.ID, Body: config}); err != nil {
		t.Fatal(err)
	}
	editable, err := svc.GetEditableConfig(t.Context(), &IDPath{ID: ep.ID})
	if err != nil {
		t.Fatal(err)
	}
	if editable.Body.Item.Config["signServerName"] != "sealdice" {
		t.Fatal("existing Lagrange account did not retain updated settings")
	}
}

func TestCreateConnectionSupportsRetainedProtocolsWithoutStartingServers(t *testing.T) {
	svc, _ := newTestService(t, false)

	tests := []struct {
		name         string
		platform     string
		config       map[string]interface{}
		wantPlatform string
		wantProtocol string
		wantUserID   string
	}{
		{"milky-lagrange-v2", "milky-internal", map[string]interface{}{"account": "10001", "builtInMode": "lagrangeV2"}, "QQ", "milky", "QQ:10001"},
		{"onebot-forward", "gocq-separate", map[string]interface{}{"account": "10002", "connectUrl": "127.0.0.1:3001", "accessToken": "tok"}, "QQ", "pureonebot", "QQ:10002"},
		{"onebot-reverse", "onebot-reverse", map[string]interface{}{"account": "10003", "reverseAddr": ":4001"}, "QQ", "pureonebot", "QQ:10003"},
		{"milky", "milky", map[string]interface{}{"wsGateway": "ws://127.0.0.1:3000/event", "restGateway": "http://127.0.0.1:3000/api"}, "QQ", "milky", ""},
		{"milky-internal", "milky-internal", map[string]interface{}{"account": "10004", "builtInMode": "yogurt"}, "QQ", "milky", "QQ:10004"},
		{"sealchat", "sealchat", map[string]interface{}{"url": "ws://127.0.0.1:3212/ws/seal", "token": "tok"}, "SEALCHAT", "", ""},
		{"satori", "satori", map[string]interface{}{"platform": "QQ", "host": "127.0.0.1", "port": 5500}, "QQ", "satori", ""},
		{"discord", "discord", map[string]interface{}{"token": "tok"}, "DISCORD", "", ""},
		{"kook", "kook", map[string]interface{}{"token": "tok"}, "KOOK", "", ""},
		{"telegram", "telegram", map[string]interface{}{"token": "tok"}, "TG", "", ""},
		{"minecraft", "minecraft", map[string]interface{}{"url": "127.0.0.1:8887"}, "MC", "", ""},
		{"dodo", "dodo", map[string]interface{}{"clientID": "cid", "token": "tok"}, "DODO", "", ""},
		{"dingtalk", "dingtalk", map[string]interface{}{"clientID": "cid", "token": "tok", "robotCode": "robot"}, "DINGTALK", "", ""},
		{"slack", "slack", map[string]interface{}{"botToken": "bt", "appToken": "at"}, "SLACK", "", ""},
		{"officialqq", "officialqq", map[string]interface{}{"appID": 12345, "appSecret": "sec", "token": "tok", "onlyQQGuild": true}, "QQ", "official", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := svc.CreateConnection(t.Context(), &CreateReq{
				Body: CreateBody{
					Platform: tt.platform,
					Config:   tt.config,
				},
			})
			if err != nil {
				t.Fatalf("CreateConnection returned error: %v", err)
			}
			item := resp.Body.Item
			if item.Platform != tt.wantPlatform {
				t.Fatalf("Platform = %q, want %q", item.Platform, tt.wantPlatform)
			}
			if item.ProtocolType != tt.wantProtocol {
				t.Fatalf("ProtocolType = %q, want %q", item.ProtocolType, tt.wantProtocol)
			}
			if tt.wantUserID != "" && item.UserID != tt.wantUserID {
				t.Fatalf("UserID = %q, want %q", item.UserID, tt.wantUserID)
			}
		})
	}
}

func TestCreateConnectionRejectsDeprecatedAndInvalidConfig(t *testing.T) {
	svc, _ := newTestService(t, false)

	if _, err := svc.CreateConnection(t.Context(), &CreateReq{
		Body: CreateBody{
			Platform: "gocq",
			Config:   map[string]interface{}{"account": "10001"},
		},
	}); err == nil {
		t.Fatalf("expected deprecated gocq create to fail")
	}

	if _, err := svc.CreateConnection(t.Context(), &CreateReq{
		Body: CreateBody{
			Platform: "gocq-separate",
			Config:   map[string]interface{}{"account": "10001"},
		},
	}); err == nil {
		t.Fatalf("expected missing connectUrl to fail")
	}
}

func TestYogurtNeoSignTokenLifecycle(t *testing.T) {
	svc, d := newTestService(t, false)
	create := func(token string) (*EndPointInfo, error) {
		resp, err := svc.CreateConnection(t.Context(), &CreateReq{Body: CreateBody{
			Platform: "milky-internal",
			Config:   map[string]interface{}{"account": "10001", "signToken": token},
		}})
		if err != nil {
			return nil, err
		}
		return resp.Body.Item, nil
	}
	if _, err := create("  "); err == nil || len(d.ImSession.EndPoints) != 0 {
		t.Fatal("blank signature token must not create a connection")
	}
	item, err := create("  issued-token  ")
	if err != nil {
		t.Fatal(err)
	}
	pa := requireTestEndpoint(t, d, item.ID).Adapter.(*dice.PlatformAdapterMilky)
	if item.Adapter["built_in_mode"] != "yogurtNeo" || pa.SignToken != "issued-token" || pa.Token != "" {
		t.Fatal("unexpected client mode or mixed signing and Milky credentials")
	}
	if _, ok := item.Adapter["signToken"]; ok {
		t.Fatal("public connection exposes signToken")
	}
	editable, err := svc.GetEditableConfig(t.Context(), &IDPath{ID: item.ID})
	if err != nil {
		t.Fatal(err)
	}
	if editable.Body.Item.Config["signToken"] != "" {
		t.Fatal("editable config must mask the signature token")
	}
	found := false
	for _, field := range editable.Body.Item.Schema {
		if field.FieldName == "signToken" && field.Sensitive {
			found = true
		}
	}
	if !found {
		t.Fatal("missing sensitive signToken field")
	}
	pa.Token = "milky-local-token"
	for _, tt := range []struct {
		name   string
		body   map[string]interface{}
		mode   string
		token  string
		reject bool
	}{
		{"retain", map[string]interface{}{"builtInMode": "yogurtNeo", "signToken": ""}, "yogurtNeo", "issued-token", false},
		{"rotate", map[string]interface{}{"signToken": "new-token"}, "yogurtNeo", "new-token", false},
		{"leave Neo", map[string]interface{}{"builtInMode": "yogurt", "signToken": "ignored"}, "yogurt", "", false},
		{"keep original Yogurt", map[string]interface{}{}, "yogurt", "", false},
		{"missing token", map[string]interface{}{"builtInMode": "yogurtNeo"}, "yogurt", "", true},
		{"invalid mode", map[string]interface{}{"builtInMode": "other"}, "yogurt", "", true},
		{"enter Neo", map[string]interface{}{"builtInMode": "yogurtNeo", "signToken": "issued-again"}, "yogurtNeo", "issued-again", false},
	} {
		_, err := svc.UpdateConnection(t.Context(), &UpdateReq{ID: item.ID, Body: tt.body})
		if (err != nil) != tt.reject {
			t.Fatalf("%s: UpdateConnection error = %v, want rejection: %t", tt.name, err, tt.reject)
		}
		if pa.BuiltInMode != tt.mode || pa.SignToken != tt.token || pa.Token != "milky-local-token" {
			t.Fatalf("%s: incorrect mode or credentials after update", tt.name)
		}
	}
}

func TestEnableWorkflowAndQRCode(t *testing.T) {
	svc, testDice := newTestService(t, false)
	resp, err := svc.CreateConnection(t.Context(), &CreateReq{
		Body: CreateBody{
			Platform: "milky-internal",
			Config:   map[string]interface{}{"account": "10001", "builtInMode": "yogurt"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConnection returned error: %v", err)
	}
	ep := requireTestEndpoint(t, testDice, resp.Body.Item.ID)

	if _, enableErr := svc.SetEnable(t.Context(), &EnableReq{
		ID:   ep.ID,
		Body: EnableBody{Enable: true},
	}); enableErr != nil {
		t.Fatalf("SetEnable returned error: %v", enableErr)
	}
	if !ep.Enable {
		t.Fatalf("endpoint should be enabled")
	}
	if _, disableErr := svc.SetEnable(t.Context(), &EnableReq{
		ID:   ep.ID,
		Body: EnableBody{Enable: false},
	}); disableErr != nil {
		t.Fatalf("SetEnable disable returned error: %v", disableErr)
	}
	if ep.Enable {
		t.Fatalf("endpoint should be disabled")
	}

	pa := ep.Adapter.(*dice.PlatformAdapterMilky)
	pa.BuiltInLoginState = dice.MilkyLoginStateQRWaitingForScan
	pa.QrCodeData = []byte("fake-png")

	workflow, err := svc.GetWorkflow(t.Context(), &IDPath{ID: ep.ID})
	if err != nil {
		t.Fatalf("GetWorkflow returned error: %v", err)
	}
	if workflow.Body.Item.State != "qrcode" || !workflow.Body.Item.HasQRCode {
		t.Fatalf("workflow = %+v, want qrcode with QRCode", workflow.Body.Item)
	}

	qrcode, err := svc.GetQRCode(t.Context(), &IDPath{ID: ep.ID})
	if err != nil {
		t.Fatalf("GetQRCode returned error: %v", err)
	}
	if !strings.HasPrefix(qrcode.Body.Item.Img, "data:image/png;base64,") {
		t.Fatalf("qrcode img should be a data URL, got %q", qrcode.Body.Item.Img)
	}
}

func TestProtocolSchemasUseSensitiveMetadata(t *testing.T) {
	t.Chdir(t.TempDir()) // A release installation has no source-tree forms.json.
	svc, _ := newTestService(t, false)
	resp, err := svc.GetSchemas(t.Context(), &request.Empty{})
	if err != nil {
		t.Fatalf("GetSchemas returned error: %v", err)
	}
	foundToken := false
	for _, it := range resp.Body.Item["discord"] {
		if it.FieldName == "token" {
			foundToken = true
			if !it.Sensitive {
				t.Fatalf("discord token should be sensitive")
			}
		}
	}
	if !foundToken {
		t.Fatalf("discord token field missing")
	}
	if _, err := dynamicform.BuildParamsByConfig(resp.Body.Item["discord"], map[string]interface{}{}); err == nil {
		t.Fatalf("missing required token should fail")
	}

	officialSchema := resp.Body.Item["officialqq"]
	if len(officialSchema) == 0 {
		t.Fatalf("officialqq schema missing")
	}
	fields := map[string]*dynamicform.FormConfigItem{}
	for _, item := range officialSchema {
		fields[item.FieldName] = item
	}
	if fields["useWebhook"] == nil || fields["webhookPath"] == nil || fields["webhookPort"] == nil {
		t.Fatalf("officialqq schema fields = %#v, want webhook fields", fields)
	}
	if fields["appID"] == nil || fields["appID"].IsRequired != dynamicform.RequiredFalse {
		t.Fatalf("officialqq appID required = %#v, want optional", fields["appID"])
	}
	if fields["appSecret"] == nil || fields["appSecret"].IsRequired != dynamicform.RequiredFalse {
		t.Fatalf("officialqq appSecret required = %#v, want optional", fields["appSecret"])
	}
}

func TestEditableConfigMasksSensitiveFieldsAndIncludesPlaceholders(t *testing.T) {
	svc, _ := newTestService(t, false)
	createResp, err := svc.CreateConnection(t.Context(), &CreateReq{
		Body: CreateBody{
			Platform: "discord",
			Config: map[string]interface{}{
				"token":              "old-token",
				"proxyURL":           "http://127.0.0.1:7890",
				"reverseProxyUrl":    "https://discord-proxy.example",
				"reverseProxyCDNUrl": "https://cdn-proxy.example",
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateConnection returned error: %v", err)
	}

	resp, err := svc.GetEditableConfig(t.Context(), &IDPath{ID: createResp.Body.Item.ID})
	if err != nil {
		t.Fatalf("GetEditableConfig returned error: %v", err)
	}
	if resp.Body.Item.ProtocolKey != "discord" {
		t.Fatalf("ProtocolKey = %q, want discord", resp.Body.Item.ProtocolKey)
	}
	if got := resp.Body.Item.Config["token"]; got != "" {
		t.Fatalf("sensitive token should be masked, got %q", got)
	}
	if got := resp.Body.Item.Config["proxyURL"]; got != "http://127.0.0.1:7890" {
		t.Fatalf("proxyURL = %q, want existing value", got)
	}
	if !resp.Body.Item.RestartRequired {
		t.Fatalf("editing connection config should require reconnect")
	}
	for _, item := range resp.Body.Item.Schema {
		if item.FieldName != "" && item.Placeholder == "" {
			t.Fatalf("schema field %s should include placeholder", item.FieldName)
		}
		if item.FieldName == "account" && !item.Readonly {
			t.Fatalf("identity field account should be readonly in edit schema")
		}
	}
}

func TestCreateConnectionSupportsOfficialQQQRCodeModeAndWorkflow(t *testing.T) {
	svc, testDice := newTestService(t, false)

	createResp, err := svc.CreateConnection(t.Context(), &CreateReq{
		Body: CreateBody{
			Platform: "officialqq",
			Config: map[string]interface{}{
				"appID":       "",
				"appSecret":   "",
				"useWebhook":  true,
				"webhookPath": "/webhook",
				"webhookPort": 8099,
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateConnection returned error: %v", err)
	}

	ep := requireTestEndpoint(t, testDice, createResp.Body.Item.ID)
	if ep.ProtocolType != "official" {
		t.Fatalf("ProtocolType = %q, want official", ep.ProtocolType)
	}
	pa, ok := ep.Adapter.(*dice.PlatformAdapterOfficialQQ)
	if !ok {
		t.Fatalf("adapter type = %T, want official qq", ep.Adapter)
	}
	if !pa.UseWebhook || pa.WebhookPath != "/webhook" || pa.WebhookPort != 8099 {
		t.Fatalf("official adapter webhook config = %#v", pa)
	}

	pa.QrLoginState = dice.OfficialQQLoginStateQRWaitingForScan
	pa.QrCodeData = []byte("official-qr")

	workflow, err := svc.GetWorkflow(t.Context(), &IDPath{ID: ep.ID})
	if err != nil {
		t.Fatalf("GetWorkflow returned error: %v", err)
	}
	if workflow.Body.Item.State != "qrcode" || !workflow.Body.Item.HasQRCode {
		t.Fatalf("workflow = %#v, want qrcode", workflow.Body.Item)
	}

	qrcode, err := svc.GetQRCode(t.Context(), &IDPath{ID: ep.ID})
	if err != nil {
		t.Fatalf("GetQRCode returned error: %v", err)
	}
	if !strings.HasPrefix(qrcode.Body.Item.Img, "data:image/png;base64,") {
		t.Fatalf("qrcode img = %q, want data url", qrcode.Body.Item.Img)
	}

	configResp, err := svc.GetEditableConfig(t.Context(), &IDPath{ID: ep.ID})
	if err != nil {
		t.Fatalf("GetEditableConfig returned error: %v", err)
	}
	if got := configResp.Body.Item.Config["useWebhook"]; got != true {
		t.Fatalf("editable config useWebhook = %#v, want true", got)
	}
	if got := configResp.Body.Item.Config["webhookPath"]; got != "/webhook" {
		t.Fatalf("editable config webhookPath = %#v, want /webhook", got)
	}
	if got := configResp.Body.Item.Config["webhookPort"]; got != 8099 {
		t.Fatalf("editable config webhookPort = %#v, want 8099", got)
	}
}

func TestUpdateConnectionPreservesSensitiveFieldsAndRejectsIdentityChange(t *testing.T) {
	svc, testDice := newTestService(t, false)
	createResp, err := svc.CreateConnection(t.Context(), &CreateReq{
		Body: CreateBody{
			Platform: "gocq-separate",
			Config: map[string]interface{}{
				"account":     "10002",
				"connectUrl":  "127.0.0.1:3001",
				"accessToken": "old-token",
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateConnection returned error: %v", err)
	}
	ep := requireTestEndpoint(t, testDice, createResp.Body.Item.ID)
	pa := ep.Adapter.(*dice.PlatformAdapterOnebot)

	if _, err := svc.UpdateConnection(t.Context(), &UpdateReq{
		ID: ep.ID,
		Body: map[string]interface{}{
			"connectUrl":  "127.0.0.1:3002",
			"accessToken": "",
			"account":     "10003",
		},
	}); err != nil {
		t.Fatalf("UpdateConnection returned error: %v", err)
	}
	if ep.UserID != "QQ:10002" {
		t.Fatalf("UserID should not be editable, got %q", ep.UserID)
	}
	if pa.ConnectURL != "ws://127.0.0.1:3002" {
		t.Fatalf("ConnectURL = %q, want normalized updated URL", pa.ConnectURL)
	}
	if pa.Token != "old-token" {
		t.Fatalf("empty sensitive accessToken should preserve old value, got %q", pa.Token)
	}
}

func requireTestEndpoint(t *testing.T, d *dice.Dice, id string) *dice.EndPointInfo {
	t.Helper()
	for _, ep := range d.ImSession.EndPoints {
		if ep != nil && ep.ID == id {
			return ep
		}
	}
	t.Fatalf("created endpoint %q not found", id)
	return nil
}
