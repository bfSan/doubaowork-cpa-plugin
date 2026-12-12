package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bfSan/doubaowork-cpa-plugin/doubaowork/internal/vision"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Only internal, allowlisted Doubao/ImageX endpoints use the CPA credential
// transport. Remote user images are fetched without cookies or a shared jar.
type attachmentTransport struct{ sender httpSender }

func (t attachmentTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.User != nil || req.URL.Port() != "" {
		return nil, errors.New("invalid upload origin")
	}
	if req.URL.Host != "www.doubao.com" && (req.Header.Get("Cookie") != "" || req.Header.Get("X-Tt-Passport-Csrf-Token") != "") {
		return nil, errors.New("cross-origin upload credentials")
	}
	var data []byte
	if req.Body != nil {
		defer req.Body.Close()
		var err error
		data, err = io.ReadAll(io.LimitReader(req.Body, vision.MaxImageBytes+1))
		if err != nil || len(data) > vision.MaxImageBytes {
			return nil, errors.New("invalid image size")
		}
	}
	r, err := t.sender.Do(pluginapi.HTTPRequest{Method: req.Method, URL: req.URL.String(), Headers: req.Header.Clone(), Body: data})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: r.StatusCode, Header: r.Headers, Body: io.NopCloser(bytes.NewReader(r.Body)), Request: req}, nil
}
func imageRefs(payload []byte) ([]vision.ImageRef, error) {
	var request struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	invalid := errors.New("unsupported image input: use a data URI or public HTTPS URL in the current user message")
	if json.Unmarshal(payload, &request) != nil {
		return nil, invalid
	}
	var refs []vision.ImageRef
	for i, m := range request.Messages {
		var parts []struct {
			Type string          `json:"type"`
			URL  json.RawMessage `json:"image_url"`
		}
		if json.Unmarshal(m.Content, &parts) != nil {
			continue
		}
		for _, part := range parts {
			if part.Type != "image_url" && part.Type != "input_image" && part.Type != "image" {
				continue
			}
			if m.Role != "user" || i != len(request.Messages)-1 {
				return nil, invalid
			}
			var src string
			if json.Unmarshal(part.URL, &src) != nil {
				var obj struct {
					URL string `json:"url"`
				}
				if json.Unmarshal(part.URL, &obj) != nil {
					return nil, invalid
				}
				src = obj.URL
			}
			if !strings.HasPrefix(src, "data:image/") {
				u, err := url.Parse(src)
				if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Port() != "" {
					return nil, invalid
				}
			}
			refs = append(refs, vision.ImageRef{URL: src})
		}
	}
	if len(refs) == 0 || len(refs) > vision.MaxImagesPerRequest {
		return nil, invalid
	}
	return refs, nil
}
func prepareImages(payload []byte, c credential, sender httpSender) ([]vision.UploadedImage, error) {
	refs, err := imageRefs(payload)
	if err != nil {
		return nil, pluginabi.NewError("invalid_image", err.Error(), 400)
	}
	inputs, err := vision.PrepareImageInputs(context.Background(), nil, refs)
	if err != nil {
		return nil, pluginabi.NewError("invalid_image", "invalid or unsafe image input", 400)
	}
	client := &http.Client{Transport: attachmentTransport{sender}, Timeout: 45 * time.Second}
	opt := vision.UploadOptions{BaseURL: webHost, RawQuery: c.webQueryParams().Encode(), Cookie: cookieHeaderFor(c.Cookies, webHost+"/", nowFunc()), CSRFToken: c.csrfToken(), UserAgent: webUserAgent}
	var out []vision.UploadedImage
	for _, img := range inputs {
		uploaded, err := vision.UploadImage(context.Background(), client, client, opt, img)
		if err != nil {
			return nil, pluginabi.NewError("upload_failed", "Doubao Work could not register the image", 502)
		}
		out = append(out, uploaded)
	}
	return out, nil
}
