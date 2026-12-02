package llm

import (
	"net/http"
	"testing"
)

func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "all_proxy", "no_proxy",
	} {
		t.Setenv(name, "")
	}
}

func TestNewHTTPClient_HonorsEnvProxy(t *testing.T) {
	clearProxyEnv(t)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:7890")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:7890")

	transport, ok := newHTTPClient().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport is %T, want *http.Transport", newHTTPClient().Transport)
	}
	if transport.Proxy == nil {
		t.Fatal("Transport.Proxy is nil; model API calls ignore the proxy environment")
	}

	req, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL, err := transport.Proxy(req)
	if err != nil {
		t.Fatalf("Transport.Proxy() error = %v", err)
	}
	if proxyURL == nil || proxyURL.Host != "127.0.0.1:7890" {
		t.Fatalf("Transport.Proxy() = %v, want 127.0.0.1:7890", proxyURL)
	}
}

func TestNewHTTPClient_NoProxyConfigured(t *testing.T) {
	clearProxyEnv(t)
	transport := newHTTPClient().Transport.(*http.Transport)
	req, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL, err := transport.Proxy(req)
	if err != nil {
		t.Fatalf("Transport.Proxy() error = %v", err)
	}
	if proxyURL != nil {
		t.Fatalf("Transport.Proxy() = %v, want nil with no proxy configured", proxyURL)
	}
}
