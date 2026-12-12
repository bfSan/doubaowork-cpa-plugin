package main

import (
	"errors"
	"fmt"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type httpSender interface {
	Do(pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error)
}

type cpaSender struct{ callbackID string }

func (s cpaSender) Do(req pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error) {
	var out pluginapi.HTTPResponse
	err := hostRPC("host.http.do", map[string]any{"host_callback_id": s.callbackID, "request": req}, &out)
	if err != nil {
		return out, fmt.Errorf("upstream transport failed")
	}
	return out, nil
}

// upstreamFailure describes a classified Doubao upstream error so both buffered
// and streaming paths map status codes, cooldown hints, and credential scope identically.
type upstreamFailure struct {
	Code             string
	Message          string
	Status           int
	RetryAfter       int
	CredentialScoped bool
	Retryable        bool
	CaptchaChallenge bool
}

func (f *upstreamFailure) Error() string {
	if f == nil {
		return ""
	}
	return f.Message
}

func decisionError(f *upstreamFailure) error {
	if f == nil {
		return pluginabi.NewError("upstream_error", "Doubao Work upstream failed", 502)
	}
	err := pluginabi.NewError(f.Code, f.Message, f.Status)
	err.Retryable = f.Retryable
	err.RetryAfterSeconds = f.RetryAfter
	err.CredentialScoped = f.CredentialScoped
	return err
}

func statusOf(err error) int {
	var f *upstreamFailure
	if errors.As(err, &f) {
		return f.Status
	}
	var p *pluginabi.Error
	if errors.As(err, &p) {
		return p.HTTPStatus
	}
	return 0
}

func pluginabiError(code, message string, status int) error {
	return pluginabi.NewError(code, message, status)
}
