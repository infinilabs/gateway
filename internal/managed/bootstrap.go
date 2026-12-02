package managed

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	gatewayConsoleURLEnv            = "GATEWAY_CONSOLE_URL"
	consoleBootstrapSecretFileEnv   = "CONSOLE_BOOTSTRAP_SECRET_FILE"
	consoleBootstrapCAFileEnv       = "CONSOLE_CA_CERT_FILE"
	consoleBootstrapServerNameEnv   = "CONSOLE_TLS_SERVER_NAME"
	consoleBootstrapWaitTimeoutEnv  = "CONSOLE_WAIT_TIMEOUT"
	consoleBootstrapWaitIntervalEnv = "CONSOLE_WAIT_INTERVAL"
	gatewayBootstrapPreparePath     = "/instance/_prepare_gateway_docker_registration"
)

type gatewayBootstrapResponse struct {
	ID         string    `json:"id"`
	Endpoint   string    `json:"endpoint"`
	Token      string    `json:"token"`
	ExpiredAt  time.Time `json:"expired_at"`
	CACert     string    `json:"ca_cert"`
	ClientCert string    `json:"client_cert"`
	ClientKey  string    `json:"client_key"`
	Version    string    `json:"version"`
}

// bootstrapManagedGateway obtains the first registration token and mTLS
// credentials from Console. It runs inside Gateway; no helper container is needed.
func bootstrapManagedGateway() (string, string, error) {
	secretFile := strings.TrimSpace(os.Getenv(consoleBootstrapSecretFileEnv))
	if secretFile == "" {
		return "", "", nil
	}
	secretBytes, err := os.ReadFile(secretFile)
	if err != nil {
		return "", "", fmt.Errorf("read Console bootstrap secret: %w", err)
	}
	secret := strings.TrimSpace(string(secretBytes))
	if len(secret) < 32 {
		return "", "", errors.New("Console bootstrap secret is missing or too short")
	}

	consoleURL := strings.TrimSpace(os.Getenv(gatewayConsoleURLEnv))
	if consoleURL == "" {
		consoleURL = strings.TrimSpace(os.Getenv("CONSOLE_URL"))
	}
	if consoleURL == "" {
		consoleURL = "http://console:9000"
	}
	parsed, err := url.Parse(consoleURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", "", errors.New("GATEWAY_CONSOLE_URL must be an absolute http(s) URL")
	}
	consoleURL = strings.TrimRight(consoleURL, "/")

	client, err := newBootstrapHTTPClient()
	if err != nil {
		return "", "", err
	}
	for {
		if err := waitForConsole(client, consoleURL); err == nil {
			break
		} else {
			fmt.Printf("[WARN] waiting for Console health check: %v; will keep waiting\n", err)
			time.Sleep(parseBootstrapDuration(consoleBootstrapWaitIntervalEnv, 3*time.Second))
		}
	}

	body, err := requestGatewayRegistration(client, consoleURL, secret)
	if err != nil {
		return "", "", err
	}
	var result gatewayBootstrapResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return "", "", fmt.Errorf("decode Console registration response: %w", err)
	}
	if strings.TrimSpace(result.Token) == "" || strings.TrimSpace(result.Endpoint) == "" || strings.TrimSpace(result.CACert) == "" || strings.TrimSpace(result.ClientCert) == "" || strings.TrimSpace(result.ClientKey) == "" {
		return "", "", errors.New("Console returned incomplete Gateway registration credentials")
	}
	if !result.ExpiredAt.IsZero() && time.Now().After(result.ExpiredAt) {
		return "", "", errors.New("Console returned an expired Gateway registration token")
	}
	endpointURL, err := url.Parse(result.Endpoint)
	if err != nil || endpointURL.Host == "" || (endpointURL.Scheme != "http" && endpointURL.Scheme != "https") {
		return "", "", errors.New("Console returned an invalid Gateway registration endpoint")
	}
	if err := persistBootstrapCertificates(result.CACert, result.ClientCert, result.ClientKey); err != nil {
		return "", "", err
	}
	return strings.TrimRight(result.Endpoint, "/"), result.Token, nil
}

// requestGatewayRegistration keeps the Gateway process alive while Console is
// starting. In particular, Console returns 503/CONSOLE_NOT_READY until its ORM
// handler is registered; the request is retried with bounded exponential backoff.
func requestGatewayRegistration(client *http.Client, consoleURL, secret string) ([]byte, error) {
	delay := parseBootstrapDuration(consoleBootstrapWaitIntervalEnv, 3*time.Second)
	const maxDelay = 60 * time.Second
	for attempt := 1; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, consoleURL+gatewayBootstrapPreparePath, bytes.NewReader([]byte("{}")))
		if err != nil {
			cancel()
			return nil, fmt.Errorf("create Gateway bootstrap request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Console-Bootstrap-Secret", secret)
		resp, requestErr := client.Do(req)
		if requestErr != nil {
			cancel()
			fmt.Printf("[WARN] Console Gateway registration request failed (attempt %d): %v; retrying in %s\n", attempt, requestErr, delay)
		} else {
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
			_ = resp.Body.Close()
			cancel()
			if readErr != nil {
				fmt.Printf("[WARN] failed to read Console Gateway registration response (attempt %d): %v; retrying in %s\n", attempt, readErr, delay)
			} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return body, nil
			} else if resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout {
				if retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After")); retryAfter != "" {
					if seconds, parseErr := time.ParseDuration(retryAfter + "s"); parseErr == nil && seconds > 0 {
						delay = seconds
					}
				}
				fmt.Printf("[WARN] Console is not ready for Gateway registration (HTTP %d, attempt %d): %s; retrying in %s\n", resp.StatusCode, attempt, strings.TrimSpace(string(body)), delay)
			} else {
				return nil, fmt.Errorf("Console registration API returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
			}
		}

		timer := time.NewTimer(delay)
		<-timer.C
		if delay < maxDelay {
			delay *= 2
			if delay > maxDelay {
				delay = maxDelay
			}
		}
	}
}

func newBootstrapHTTPClient() (*http.Client, error) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if name := strings.TrimSpace(os.Getenv(consoleBootstrapServerNameEnv)); name != "" {
		tlsConfig.ServerName = name
	}
	caPattern := strings.TrimSpace(os.Getenv(consoleBootstrapCAFileEnv))
	if caPattern != "" {
		matches, err := filepath.Glob(caPattern)
		if err != nil {
			return nil, fmt.Errorf("resolve Console CA certificate path: %w", err)
		}
		sort.Slice(matches, func(i, j int) bool {
			a, ea := os.Stat(matches[i])
			b, eb := os.Stat(matches[j])
			return ea == nil && (eb != nil || a.ModTime().After(b.ModTime()))
		})
		if len(matches) == 0 {
			return nil, fmt.Errorf("Console CA certificate not found: %s", caPattern)
		}
		pem, err := os.ReadFile(matches[0])
		if err != nil {
			return nil, fmt.Errorf("read Console CA certificate: %w", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("Console CA certificate contains no valid certificates")
		}
		tlsConfig.RootCAs = roots
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		TLSClientConfig:       tlsConfig,
	}
	return &http.Client{Transport: transport, Timeout: 30 * time.Second}, nil
}

func waitForConsole(client *http.Client, consoleURL string) error {
	timeout := parseBootstrapDuration(consoleBootstrapWaitTimeoutEnv, 10*time.Minute)
	interval := parseBootstrapDuration(consoleBootstrapWaitIntervalEnv, 3*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var lastErr error
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, consoleURL+"/health", nil)
		if err == nil {
			resp, requestErr := client.Do(req)
			if requestErr == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
				_ = resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					return nil
				}
				lastErr = fmt.Errorf("health endpoint returned HTTP %d", resp.StatusCode)
			} else {
				lastErr = requestErr
			}
		} else {
			lastErr = err
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("Console did not become healthy within %s (last check: %v): %w", timeout, lastErr, ctx.Err())
		case <-timer.C:
		}
	}
}

func parseBootstrapDuration(name string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func persistBootstrapCertificates(ca, cert, key string) error {
	dir := filepath.Join(gatewayDataDir(), "managed-console-certs")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create managed Console certificate directory: %w", err)
	}
	for _, item := range []struct {
		name, value string
		mode        os.FileMode
	}{
		{"ca.crt", strings.TrimSpace(ca) + "\n", 0o640},
		{"client.crt", strings.TrimSpace(cert) + "\n", 0o640},
		{"client.key", strings.TrimSpace(key) + "\n", 0o600},
	} {
		if err := writeBootstrapFile(filepath.Join(dir, item.name), []byte(item.value), item.mode); err != nil {
			return fmt.Errorf("persist Console %s: %w", item.name, err)
		}
	}
	return nil
}

func writeBootstrapFile(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
