package managed

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"infini.sh/framework/core/config"
	"infini.sh/framework/core/global"
)

func TestConfigureManagedRegistrationFromEnvironmentBootstrapsOnce(t *testing.T) {
	oldConfig := global.Env().SystemConfig.Configs
	oldLoadManager := loadManagerAccessToken
	oldLoadBootstrap := loadBootstrapToken
	oldSaveBootstrap := saveBootstrapToken
	t.Cleanup(func() {
		global.Env().SystemConfig.Configs = oldConfig
		loadManagerAccessToken = oldLoadManager
		loadBootstrapToken = oldLoadBootstrap
		saveBootstrapToken = oldSaveBootstrap
	})

	global.Env().SystemConfig.Configs = config.ConfigsConfig{}
	t.Setenv(gatewayConsoleEndpointEnv, "http://console.example.com/")
	t.Setenv(gatewayRegistrationTokenEnv, "one-time-registration-token")

	persistedBootstrap := ""
	loadManagerAccessToken = func() (string, error) { return "", nil }
	loadBootstrapToken = func() (string, error) { return persistedBootstrap, nil }
	saveBootstrapToken = func(value string) error { persistedBootstrap = value; return nil }

	if err := configureManagedRegistrationFromEnvironment(); err != nil {
		t.Fatalf("configure registration: %v", err)
	}
	cfg := global.Env().SystemConfig.Configs
	if !cfg.Managed {
		t.Fatal("expected managed mode to be enabled")
	}
	if len(cfg.Servers) != 1 || cfg.Servers[0] != "http://console.example.com" {
		t.Fatalf("unexpected manager servers: %#v", cfg.Servers)
	}
	if got := cfg.ManagerConfig.AccessToken.Get(); got != "one-time-registration-token" {
		t.Fatalf("unexpected bootstrap access token: %q", got)
	}
	if persistedBootstrap != "one-time-registration-token" {
		t.Fatalf("bootstrap token was not persisted: %q", persistedBootstrap)
	}
}

func TestConfigureManagedRegistrationPrefersExchangedTokenOnRestart(t *testing.T) {
	oldConfig := global.Env().SystemConfig.Configs
	oldLoadManager := loadManagerAccessToken
	oldLoadBootstrap := loadBootstrapToken
	oldSaveBootstrap := saveBootstrapToken
	t.Cleanup(func() {
		global.Env().SystemConfig.Configs = oldConfig
		loadManagerAccessToken = oldLoadManager
		loadBootstrapToken = oldLoadBootstrap
		saveBootstrapToken = oldSaveBootstrap
	})

	global.Env().SystemConfig.Configs = config.ConfigsConfig{}
	t.Setenv(gatewayConsoleEndpointEnv, "http://console.example.com")
	t.Setenv(gatewayRegistrationTokenEnv, "expired-bootstrap-token")

	savedBootstrap := ""
	loadManagerAccessToken = func() (string, error) { return "exchanged-manager-api-token", nil }
	loadBootstrapToken = func() (string, error) { return savedBootstrap, nil }
	saveBootstrapToken = func(value string) error { savedBootstrap = value; return nil }

	if err := configureManagedRegistrationFromEnvironment(); err != nil {
		t.Fatalf("configure registration: %v", err)
	}
	if got := global.Env().SystemConfig.Configs.ManagerConfig.AccessToken.Get(); got != "exchanged-manager-api-token" {
		t.Fatalf("restart must prefer exchanged manager token, got %q", got)
	}
	if savedBootstrap != "expired-bootstrap-token" {
		t.Fatalf("expected bootstrap token to remain separately persisted, got %q", savedBootstrap)
	}
}

func TestConfigureManagedRegistrationRejectsInvalidEndpoint(t *testing.T) {
	oldConfig := global.Env().SystemConfig.Configs
	oldLoadManager := loadManagerAccessToken
	oldLoadBootstrap := loadBootstrapToken
	oldSaveBootstrap := saveBootstrapToken
	t.Cleanup(func() {
		global.Env().SystemConfig.Configs = oldConfig
		loadManagerAccessToken = oldLoadManager
		loadBootstrapToken = oldLoadBootstrap
		saveBootstrapToken = oldSaveBootstrap
	})

	global.Env().SystemConfig.Configs = config.ConfigsConfig{}
	t.Setenv(gatewayConsoleEndpointEnv, "console.example.com")
	t.Setenv(gatewayRegistrationTokenEnv, "token")
	loadManagerAccessToken = func() (string, error) { return "", nil }
	loadBootstrapToken = func() (string, error) { return "", nil }
	saveBootstrapToken = func(string) error { return nil }

	if err := configureManagedRegistrationFromEnvironment(); err == nil {
		t.Fatal("expected invalid endpoint error")
	}
}

func TestConfigureConsoleMTLSWritesClientCredentials(t *testing.T) {
	oldDataDir := gatewayDataDir
	t.Cleanup(func() { gatewayDataDir = oldDataDir })
	configDir := t.TempDir()
	gatewayDataDir = func() string { return configDir }
	t.Setenv(gatewayConsoleCACertEnv, "test-ca-pem")
	t.Setenv(gatewayConsoleClientCertEnv, "test-client-cert-pem")
	t.Setenv(gatewayConsoleClientKeyEnv, "test-client-key-pem")

	cfg := &config.ConfigsConfig{}
	if err := configureConsoleMTLS(cfg); err != nil {
		t.Fatalf("configure Console mTLS: %v", err)
	}
	if !cfg.TLSConfig.TLSEnabled {
		t.Fatal("expected managed Console TLS to be enabled")
	}
	if cfg.TLSConfig.TLSCertFile == "" || cfg.TLSConfig.TLSKeyFile == "" || cfg.TLSConfig.TLSCACertFile == "" {
		t.Fatalf("expected all certificate paths to be configured: %#v", cfg.TLSConfig)
	}
	for path, expected := range map[string]string{
		cfg.TLSConfig.TLSCertFile:   "test-client-cert-pem\n",
		cfg.TLSConfig.TLSKeyFile:    "test-client-key-pem\n",
		cfg.TLSConfig.TLSCACertFile: "test-ca-pem\n",
	} {
		actual, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read generated certificate %s: %v", path, err)
		}
		if string(actual) != expected {
			t.Fatalf("unexpected certificate content in %s: %q", path, string(actual))
		}
	}

	// Simulate a recreated container with the same data volume and no PEM env vars.
	for _, key := range []string{gatewayConsoleCACertEnv, gatewayConsoleClientCertEnv, gatewayConsoleClientKeyEnv} {
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
	}
	restored := &config.ConfigsConfig{}
	if err := configureConsoleMTLS(restored); err != nil {
		t.Fatalf("restore persisted Console mTLS: %v", err)
	}
	if !restored.TLSConfig.TLSEnabled || restored.TLSConfig.TLSKeyFile != cfg.TLSConfig.TLSKeyFile {
		t.Fatalf("expected Console mTLS settings to restore from data volume: %#v", restored.TLSConfig)
	}
}

func TestReadEnvValueOrFile(t *testing.T) {
	file := t.TempDir() + "/registration.token"
	if err := os.WriteFile(file, []byte("token-from-file\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	t.Setenv("TEST_REGISTRATION_TOKEN", "")
	t.Setenv("TEST_REGISTRATION_TOKEN_FILE", file)
	got, err := readEnvValueOrFile("TEST_REGISTRATION_TOKEN", "TEST_REGISTRATION_TOKEN_FILE")
	if err != nil {
		t.Fatalf("read token file: %v", err)
	}
	if got != "token-from-file\n" {
		t.Fatalf("unexpected token value: %q", got)
	}
	t.Setenv("TEST_REGISTRATION_TOKEN_FILE", file+".removed")
	got, err = readEnvValueOrFile("TEST_REGISTRATION_TOKEN", "TEST_REGISTRATION_TOKEN_FILE")
	if err != nil || got != "" {
		t.Fatalf("missing secret file should fall back to persisted keystore, got value=%q err=%v", got, err)
	}
}

func TestConfigureManagedRegistrationReadsConsoleEndpointFile(t *testing.T) {
	oldConfig := global.Env().SystemConfig.Configs
	oldLoadManager := loadManagerAccessToken
	oldLoadBootstrap := loadBootstrapToken
	oldSaveBootstrap := saveBootstrapToken
	oldDataDir := gatewayDataDir
	t.Cleanup(func() {
		global.Env().SystemConfig.Configs = oldConfig
		loadManagerAccessToken = oldLoadManager
		loadBootstrapToken = oldLoadBootstrap
		saveBootstrapToken = oldSaveBootstrap
		gatewayDataDir = oldDataDir
	})

	global.Env().SystemConfig.Configs = config.ConfigsConfig{}
	gatewayDataDir = func() string { return t.TempDir() }
	t.Setenv(gatewayConsoleCACertEnv, "test-ca")
	t.Setenv(gatewayConsoleClientCertEnv, "test-cert")
	t.Setenv(gatewayConsoleClientKeyEnv, "test-key")
	endpointFile := t.TempDir() + "/console.endpoint"
	if err := os.WriteFile(endpointFile, []byte("https://console.example.com:9000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(gatewayConsoleEndpointEnv, "")
	t.Setenv(gatewayConsoleEndpointFileEnv, endpointFile)
	t.Setenv(gatewayRegistrationTokenEnv, "bootstrap-token")
	t.Setenv(gatewayRegistrationTokenFileEnv, "")

	persistedBootstrap := ""
	loadManagerAccessToken = func() (string, error) { return "", nil }
	loadBootstrapToken = func() (string, error) { return persistedBootstrap, nil }
	saveBootstrapToken = func(value string) error { persistedBootstrap = value; return nil }

	if err := configureManagedRegistrationFromEnvironment(); err != nil {
		t.Fatalf("configure registration: %v", err)
	}
	got := global.Env().SystemConfig.Configs.Servers
	if len(got) != 1 || got[0] != "https://console.example.com:9000" {
		t.Fatalf("unexpected Console endpoint from file: %#v", got)
	}
}

func TestBootstrapManagedGatewayRequestsAndPersistsCredentials(t *testing.T) {
	secretFile := t.TempDir() + "/gateway-bootstrap.secret"
	if err := os.WriteFile(secretFile, []byte("0123456789abcdef0123456789abcdef0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	oldDataDir := gatewayDataDir
	gatewayDataDir = func() string { return dataDir }
	t.Cleanup(func() { gatewayDataDir = oldDataDir })

	registrationAttempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case gatewayBootstrapPreparePath:
			registrationAttempts++
			if got := r.Header.Get("X-Console-Bootstrap-Secret"); got != "0123456789abcdef0123456789abcdef0123456789abcdef" {
				t.Errorf("unexpected bootstrap secret: %q", got)
			}
			if registrationAttempts == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"status":"pending","code":"CONSOLE_NOT_READY","retryable":true}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"id-1","endpoint":"http://console.example.com:9000","token":"one-time-token","expired_at":"2099-01-01T00:00:00Z","ca_cert":"ca-pem","client_cert":"client-cert-pem","client_key":"client-key-pem"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv(consoleBootstrapSecretFileEnv, secretFile)
	t.Setenv(gatewayConsoleURLEnv, server.URL)
	t.Setenv(consoleBootstrapCAFileEnv, "")
	t.Setenv(consoleBootstrapServerNameEnv, "")
	t.Setenv(consoleBootstrapWaitTimeoutEnv, "2s")
	t.Setenv(consoleBootstrapWaitIntervalEnv, "10ms")

	endpoint, token, err := bootstrapManagedGateway()
	if err != nil {
		t.Fatalf("bootstrap Gateway: %v", err)
	}
	if endpoint != "http://console.example.com:9000" || token != "one-time-token" {
		t.Fatalf("unexpected bootstrap result: endpoint=%q token=%q", endpoint, token)
	}
	if registrationAttempts != 2 {
		t.Fatalf("expected Gateway to retry after Console HTTP 503, got %d registration attempts", registrationAttempts)
	}
	certDir := filepath.Join(dataDir, "managed-console-certs")
	for name, expected := range map[string]string{"ca.crt": "ca-pem\n", "client.crt": "client-cert-pem\n", "client.key": "client-key-pem\n"} {
		actual, err := os.ReadFile(filepath.Join(certDir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if string(actual) != expected {
			t.Fatalf("unexpected %s contents: %q", name, actual)
		}
	}
	info, err := os.Stat(filepath.Join(certDir, "client.key"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("client private key must have mode 0600, info=%v err=%v", info, err)
	}
}

func TestManagedRegistrationUsesConsoleURLAfterBootstrapRestart(t *testing.T) {
	oldConfig := global.Env().SystemConfig.Configs
	oldLoadManager := loadManagerAccessToken
	oldLoadBootstrap := loadBootstrapToken
	oldSaveBootstrap := saveBootstrapToken
	oldDataDir := gatewayDataDir
	t.Cleanup(func() {
		global.Env().SystemConfig.Configs = oldConfig
		loadManagerAccessToken = oldLoadManager
		loadBootstrapToken = oldLoadBootstrap
		saveBootstrapToken = oldSaveBootstrap
		gatewayDataDir = oldDataDir
	})
	global.Env().SystemConfig.Configs = config.ConfigsConfig{}
	gatewayDataDir = func() string { return t.TempDir() }
	t.Setenv(consoleBootstrapSecretFileEnv, "/unused-on-restart")
	t.Setenv(gatewayConsoleURLEnv, "https://console:9000")
	t.Setenv(gatewayConsoleEndpointEnv, "")
	t.Setenv(gatewayConsoleEndpointFileEnv, "")
	t.Setenv(gatewayRegistrationTokenEnv, "")
	t.Setenv(gatewayRegistrationTokenFileEnv, "")
	t.Setenv(gatewayConsoleCACertEnv, "ca-pem")
	t.Setenv(gatewayConsoleClientCertEnv, "client-cert-pem")
	t.Setenv(gatewayConsoleClientKeyEnv, "client-key-pem")
	loadManagerAccessToken = func() (string, error) { return "persisted-manager-token", nil }
	loadBootstrapToken = func() (string, error) { return "", nil }
	saveBootstrapToken = func(string) error { return nil }

	if err := configureManagedRegistrationFromEnvironment(); err != nil {
		t.Fatalf("configure registration after restart: %v", err)
	}
	cfg := global.Env().SystemConfig.Configs
	if len(cfg.Servers) != 1 || cfg.Servers[0] != "https://console:9000" {
		t.Fatalf("expected Console URL to be restored on restart, got %#v", cfg.Servers)
	}
	if !cfg.Managed || cfg.ManagerConfig.AccessToken.Get() != "persisted-manager-token" {
		t.Fatalf("expected persisted manager token and Managed mode, got %#v", cfg)
	}
}
