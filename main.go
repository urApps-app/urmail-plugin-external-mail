//go:build wasip1

// Package main is the WASM (wasip1) entrypoint for the urMail External Mail Sync plugin.
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"sync"

	"github.com/urApps-app/urmail-plugin-external-mail/extapp"
	plugingo "github.com/urApps-app/urmail/sdk/plugin-go"
)

type sdkPlatform struct{}

func (sdkPlatform) HostAPICall(_ context.Context, req plugingo.HostAPICallRequest) (plugingo.HostAPICallResponse, error) {
	return plugingo.HostAPICall(req)
}

func (sdkPlatform) DoHTTPRequest(_ context.Context, req plugingo.OutboundHTTPRequest) (plugingo.OutboundHTTPResponse, error) {
	return plugingo.DoHTTPRequest(req)
}

func (sdkPlatform) MailIMAPOp(_ context.Context, req plugingo.IMAPOpRequest) (plugingo.IMAPOpResponse, error) {
	return plugingo.MailIMAPOp(req)
}

func (sdkPlatform) MailSMTPSend(_ context.Context, req plugingo.SMTPSendRequest) (plugingo.SMTPSendResponse, error) {
	return plugingo.MailSMTPSend(req)
}

func (sdkPlatform) KVGet(_ context.Context, key string) ([]byte, bool, error) {
	resp, err := plugingo.KVGet(key)
	if err != nil {
		return nil, false, err
	}
	if resp.Error != "" {
		return nil, false, errors.New(resp.Error)
	}
	if !resp.Found {
		return nil, false, nil
	}
	raw, err := base64.StdEncoding.DecodeString(resp.ValueB64)
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

func (sdkPlatform) KVPut(_ context.Context, key string, val []byte, ttlSeconds int64) error {
	resp, err := plugingo.KVPut(plugingo.KVPutRequest{
		Key:        key,
		ValueB64:   base64.StdEncoding.EncodeToString(val),
		TTLSeconds: ttlSeconds,
	})
	if err != nil {
		return err
	}
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	return nil
}

func (sdkPlatform) KVDelete(_ context.Context, key string) error {
	resp, err := plugingo.KVDelete(key)
	if err != nil {
		return err
	}
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	return nil
}

func (sdkPlatform) KVList(_ context.Context, prefix string, limit int) ([]string, error) {
	resp, err := plugingo.KVList(plugingo.KVListRequest{
		Prefix: prefix,
		Limit:  limit,
	})
	if err != nil {
		return nil, err
	}
	if resp.Error != "" {
		return nil, errors.New(resp.Error)
	}
	return resp.Keys, nil
}

func (sdkPlatform) Log(level, msg string, fields map[string]any) {
	plugingo.Log(level, msg, fields)
}

func (sdkPlatform) NowUnix() int64 {
	return int64(plugingo.NowUnix())
}

func (sdkPlatform) RandomBytes(n int) []byte {
	if n <= 0 {
		return nil
	}
	return plugingo.RandomBytes(uint64(n))
}

var (
	pluginOnce sync.Once
	pluginApp  *extapp.WASMPlugin
	pluginErr  error
)

func getPlugin() (*extapp.WASMPlugin, error) {
	pluginOnce.Do(func() {
		pluginApp, pluginErr = extapp.NewWASMPlugin(sdkPlatform{})
	})
	return pluginApp, pluginErr
}

//go:wasmexport handle_http
func handleHTTP() (rc int32) {
	defer func() {
		if r := recover(); r != nil {
			rc = plugingo.OutputJSON(plugingo.HTTPResponse{Status: 500})
		}
	}()
	var req plugingo.HTTPRequest
	if err := plugingo.InputJSON(&req); err != nil {
		return plugingo.OutputJSON(plugingo.HTTPResponse{Status: 400})
	}
	app, err := getPlugin()
	if err != nil {
		return plugingo.OutputJSON(plugingo.HTTPResponse{Status: 500})
	}
	resp := app.HandleHTTP(context.Background(), req)
	return plugingo.OutputJSON(resp)
}

//go:wasmexport on_event
func onEvent() (rc int32) {
	defer func() {
		if r := recover(); r != nil {
			rc = plugingo.OutputJSON(plugingo.EventResponse{OK: false})
		}
	}()
	return plugingo.OutputJSON(plugingo.EventResponse{OK: true})
}

//go:wasmexport on_action
func onAction() (rc int32) {
	defer func() {
		if r := recover(); r != nil {
			rc = plugingo.OutputJSON(plugingo.ActionResponse{OK: false, Error: "internal panic"})
		}
	}()
	var req plugingo.ActionRequest
	if err := plugingo.InputJSON(&req); err != nil {
		return plugingo.OutputJSON(plugingo.ActionResponse{OK: false, Error: err.Error()})
	}
	app, err := getPlugin()
	if err != nil {
		return plugingo.OutputJSON(plugingo.ActionResponse{OK: false, Error: err.Error()})
	}
	return plugingo.OutputJSON(app.OnAction(context.Background(), req))
}

//go:wasmexport on_tick
func onTick() (rc int32) {
	defer func() {
		if r := recover(); r != nil {
			rc = plugingo.OutputJSON(plugingo.TickResponse{OK: false, Error: "internal panic"})
		}
	}()
	var req plugingo.TickRequest
	if err := plugingo.InputJSON(&req); err != nil {
		return plugingo.OutputJSON(plugingo.TickResponse{OK: false, Error: err.Error()})
	}
	app, err := getPlugin()
	if err != nil {
		return plugingo.OutputJSON(plugingo.TickResponse{OK: false, Error: err.Error()})
	}
	return plugingo.OutputJSON(app.OnTick(context.Background(), req))
}

//go:wasmexport on_config_changed
func onConfigChanged() (rc int32) {
	defer func() {
		if r := recover(); r != nil {
			rc = plugingo.OutputJSON(plugingo.StatusResponse{OK: false, Error: "internal panic"})
		}
	}()
	app, err := getPlugin()
	if err != nil {
		return plugingo.OutputJSON(plugingo.StatusResponse{OK: false, Error: err.Error()})
	}
	return plugingo.OutputJSON(app.OnConfigChanged(context.Background()))
}

type lifecycleEventRequest struct {
	Event     string `json:"event"`
	PurgeData bool   `json:"purge_data,omitempty"`
	Timestamp int64  `json:"timestamp"`
}

//go:wasmexport on_activate
func onActivate() (rc int32) {
	defer func() {
		if r := recover(); r != nil {
			rc = plugingo.OutputJSON(plugingo.StatusResponse{OK: false, Error: "internal panic"})
		}
	}()
	var req lifecycleEventRequest
	if err := plugingo.InputJSON(&req); err != nil {
		return plugingo.OutputJSON(plugingo.StatusResponse{OK: false, Error: err.Error()})
	}
	app, err := getPlugin()
	if err != nil {
		return plugingo.OutputJSON(plugingo.StatusResponse{OK: false, Error: err.Error()})
	}
	return plugingo.OutputJSON(app.OnActivate(context.Background(), req.Timestamp))
}

//go:wasmexport on_deactivate
func onDeactivate() (rc int32) {
	defer func() {
		if r := recover(); r != nil {
			rc = plugingo.OutputJSON(plugingo.StatusResponse{OK: false, Error: "internal panic"})
		}
	}()
	var req lifecycleEventRequest
	if err := plugingo.InputJSON(&req); err != nil {
		return plugingo.OutputJSON(plugingo.StatusResponse{OK: false, Error: err.Error()})
	}
	app, err := getPlugin()
	if err != nil {
		return plugingo.OutputJSON(plugingo.StatusResponse{OK: false, Error: err.Error()})
	}
	return plugingo.OutputJSON(app.OnDeactivate(context.Background(), req.Timestamp, req.PurgeData))
}

func main() {}

//go:wasmexport on_source
func onSource() (rc int32) {
	defer func() {
		if recover() != nil {
			rc = plugingo.OutputJSON(plugingo.ProviderResponse{Error: "SOURCE_UNAVAILABLE"})
		}
	}()
	var req plugingo.ProviderRequest
	if err := plugingo.InputJSON(&req); err != nil {
		return plugingo.OutputJSON(plugingo.ProviderResponse{Error: "INVALID_PARAMS"})
	}
	app, err := getPlugin()
	if err != nil {
		return plugingo.OutputJSON(plugingo.ProviderResponse{Error: "SOURCE_UNAVAILABLE"})
	}
	return plugingo.OutputJSON(app.OnSource(context.Background(), req))
}

//go:wasmexport on_mcp_tool
func onMCPTool() (rc int32) {
	defer func() {
		if recover() != nil {
			rc = plugingo.OutputJSON(plugingo.ProviderResponse{Error: "INTERNAL_ERROR"})
		}
	}()
	var req plugingo.ProviderRequest
	if err := plugingo.InputJSON(&req); err != nil {
		return plugingo.OutputJSON(plugingo.ProviderResponse{Error: "INVALID_PARAMS"})
	}
	app, err := getPlugin()
	if err != nil {
		return plugingo.OutputJSON(plugingo.ProviderResponse{Error: "SOURCE_UNAVAILABLE"})
	}
	return plugingo.OutputJSON(app.OnMCPTool(context.Background(), req))
}

func (sdkPlatform) KVPage(_ context.Context, prefix, cursor string, limit int) ([]string, string, error) {
	page, err := plugingo.KVListPage(prefix, cursor, limit)
	return page.Keys, page.NextCursor, err
}

func (sdkPlatform) KVPublish(_ context.Context, key string, value []byte, digest, guard string, ttl int64) error {
	resp, err := plugingo.KVConditionalPut(plugingo.KVConditionalPutRequest{ConditionalKey: key, IfDigest: digest, ValueB64: base64.StdEncoding.EncodeToString(value), GuardKey: guard, TTLSeconds: ttl})
	if err != nil {
		return err
	}
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	if !resp.OK {
		return errors.New("conditional KV write unconfirmed")
	}
	return nil
}
