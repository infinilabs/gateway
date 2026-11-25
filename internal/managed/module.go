/* ©INFINI, All Rights Reserved.
 * mail: contact#infini.ltd */

package managed

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"infini.sh/framework/core/config"
	"infini.sh/framework/core/global"
	"infini.sh/framework/core/module"
	ucfg "infini.sh/framework/lib/go-ucfg"
	configcommon "infini.sh/framework/modules/configs/common"
)

const (
	moduleName                      = "managed_gateway_bootstrap"
	gatewayConsoleEndpointEnv       = "GATEWAY_CONSOLE_ENDPOINT"
	gatewayConsoleEndpointFileEnv   = "GATEWAY_CONSOLE_ENDPOINT_FILE"
	gatewayRegistrationTokenEnv     = "GATEWAY_REGISTRATION_TOKEN"
	gatewayRegistrationTokenFileEnv = "GATEWAY_REGISTRATION_TOKEN_FILE"
	gatewayConsoleCACertEnv         = "GATEWAY_CONSOLE_CA_CERT"
	gatewayConsoleClientCertEnv     = "GATEWAY_CONSOLE_CLIENT_CERT"
	gatewayConsoleClientKeyEnv      = "GATEWAY_CONSOLE_CLIENT_KEY"
	gatewayConsoleCACertFileEnv     = "GATEWAY_CONSOLE_CA_CERT_FILE"
	gatewayConsoleClientCertFileEnv = "GATEWAY_CONSOLE_CLIENT_CERT_FILE"
	gatewayConsoleClientKeyFileEnv  = "GATEWAY_CONSOLE_CLIENT_KEY_FILE"
)

var loadBootstrapToken = func() (string, error) {
	return configcommon.LoadTokenFromKeystore(configcommon.ManagerBootstrapTokenKeystoreKey)
}
var loadManagerAccessToken = func() (string, error) {
	return configcommon.LoadTokenFromKeystore(managerAccessTokenKey)
}
var saveBootstrapToken = func(value string) error {
	return configcommon.SaveTokenToKeystore(configcommon.ManagerBootstrapTokenKeystoreKey, value)
}
var gatewayDataDir = func() string {
	return global.Env().GetDataDir()
}

func init() {
	module.RegisterModuleWithPriority(&ManagedModule{}, 100)
}

type ManagedModule struct{}

func (m *ManagedModule) Name() string {
	return moduleName
}

func (m *ManagedModule) Setup() {
	if err := configureManagedRegistrationFromEnvironment(); err != nil {
		panic(fmt.Errorf("failed to configure managed gateway registration from environment: %w", err))
	}
	RegisterTokenExchangeCallback()
}

// configureManagedRegistrationFromEnvironment enables the existing managed registration
// flow for container deployments. The bootstrap token is kept separately from the
// exchanged manager API token so restarts never replace a valid long-lived token with
// an expired/consumed registration token.
func configureManagedRegistrationFromEnvironment() error {
	// Docker deployments provide the Console bootstrap secret file. In that case
	// Gateway performs its own one-time registration before configuring Managed mode.
	if strings.TrimSpace(os.Getenv(consoleBootstrapSecretFileEnv)) != "" {
		managerToken, err := loadManagerAccessToken()
		if err != nil {
			return fmt.Errorf("load persisted manager API token: %w", err)
		}
		bootstrapToken, err := loadBootstrapToken()
		if err != nil {
			return fmt.Errorf("load persisted bootstrap registration token: %w", err)
		}
		if managerToken == "" && bootstrapToken == "" && strings.TrimSpace(os.Getenv(gatewayRegistrationTokenEnv)) == "" && strings.TrimSpace(os.Getenv(gatewayRegistrationTokenFileEnv)) == "" {
			endpoint, token, err := bootstrapManagedGateway()
			if err != nil {
				return err
			}
			if endpoint != "" && token != "" {
				if err := saveBootstrapToken(token); err != nil {
					return fmt.Errorf("persist bootstrap registration token: %w", err)
				}
				if err := os.Setenv(gatewayConsoleEndpointEnv, endpoint); err != nil {
					return err
				}
				if err := os.Setenv(gatewayRegistrationTokenEnv, token); err != nil {
					return err
				}
			}
		}
	}

	endpoint, err := readEnvValueOrFile(gatewayConsoleEndpointEnv, gatewayConsoleEndpointFileEnv)
	if err != nil {
		return fmt.Errorf("read Console endpoint: %w", err)
	}
	endpoint = strings.TrimSpace(endpoint)
	// After the first successful bootstrap, the one-time token may be gone while
	// the exchanged manager token and certificates remain in Gateway's data volume.
	// Keep the Console URL available as the endpoint on every subsequent restart.
	if endpoint == "" && strings.TrimSpace(os.Getenv(consoleBootstrapSecretFileEnv)) != "" {
		endpoint = strings.TrimSpace(os.Getenv(gatewayConsoleURLEnv))
		if endpoint == "" {
			endpoint = strings.TrimSpace(os.Getenv("CONSOLE_URL"))
		}
	}
	registrationToken, err := readEnvValueOrFile(gatewayRegistrationTokenEnv, gatewayRegistrationTokenFileEnv)
	if err != nil {
		return err
	}
	registrationToken = strings.TrimSpace(registrationToken)
	if endpoint == "" && registrationToken == "" {
		return nil
	}

	cfg := &global.Env().SystemConfig.Configs
	if endpoint != "" {
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return fmt.Errorf("%s must be an absolute http(s) URL", gatewayConsoleEndpointEnv)
		}
		cfg.Servers = []string{strings.TrimRight(endpoint, "/")}
	}
	if err := configureConsoleMTLS(cfg); err != nil {
		return err
	}
	if endpoint != "" && strings.HasPrefix(endpoint, "https://") && !cfg.TLSConfig.TLSEnabled {
		return fmt.Errorf("HTTPS Console registration requires Console client certificates; request them from /instance/_prepare_gateway_docker_registration and provide the certificate environment variables or their _FILE variants")
	}

	// A supplied bootstrap token is persisted once in its own slot. Do not put it
	// in CONFIGS_MANAGER_ACCESS_TOKEN: that key is rotated to the manager API token
	// after the first successful exchange.
	if registrationToken != "" {
		if err := saveBootstrapToken(registrationToken); err != nil {
			return fmt.Errorf("persist bootstrap registration token: %w", err)
		}
	}

	managerToken, err := loadManagerAccessToken()
	if err != nil {
		return fmt.Errorf("load persisted manager API token: %w", err)
	}
	if managerToken == "" {
		managerToken, err = loadBootstrapToken()
		if err != nil {
			return fmt.Errorf("load bootstrap registration token: %w", err)
		}
	}
	if managerToken == "" {
		return fmt.Errorf("managed gateway registration requires %s or %s on first startup", gatewayRegistrationTokenEnv, gatewayRegistrationTokenFileEnv)
	}
	if len(cfg.Servers) == 0 {
		return fmt.Errorf("managed gateway registration requires %s or an existing configs.servers setting", gatewayConsoleEndpointEnv)
	}

	cfg.Managed = true
	cfg.ManagerConfig.AccessToken = ucfg.SecretString(managerToken)
	return nil
}

func configureConsoleMTLS(cfg *config.ConfigsConfig) error {
	caCert, err := readEnvValueOrFile(gatewayConsoleCACertEnv, gatewayConsoleCACertFileEnv)
	if err != nil {
		return err
	}
	clientCert, err := readEnvValueOrFile(gatewayConsoleClientCertEnv, gatewayConsoleClientCertFileEnv)
	if err != nil {
		return err
	}
	clientKey, err := readEnvValueOrFile(gatewayConsoleClientKeyEnv, gatewayConsoleClientKeyFileEnv)
	if err != nil {
		return err
	}
	provided := caCert != "" || clientCert != "" || clientKey != ""
	if provided && (caCert == "" || clientCert == "" || clientKey == "") {
		return fmt.Errorf("Console CA certificate, client certificate and client key must be provided together")
	}

	dataDir := gatewayDataDir()
	if dataDir == "" {
		return fmt.Errorf("gateway data directory is empty")
	}
	certDir := filepath.Join(dataDir, "managed-console-certs")
	certPath := filepath.Join(certDir, "client.crt")
	keyPath := filepath.Join(certDir, "client.key")
	caPath := filepath.Join(certDir, "ca.crt")

	if provided {
		if err := os.MkdirAll(certDir, 0o750); err != nil {
			return fmt.Errorf("create managed Console certificate directory: %w", err)
		}
		if err := os.WriteFile(certPath, []byte(strings.TrimSpace(clientCert)+"\n"), 0o640); err != nil {
			return fmt.Errorf("write Console client certificate: %w", err)
		}
		if err := os.WriteFile(keyPath, []byte(strings.TrimSpace(clientKey)+"\n"), 0o600); err != nil {
			return fmt.Errorf("write Console client private key: %w", err)
		}
		if err := os.WriteFile(caPath, []byte(strings.TrimSpace(caCert)+"\n"), 0o640); err != nil {
			return fmt.Errorf("write Console CA certificate: %w", err)
		}
	}

	// Certificates live under path.data, not the container layer. They are
	// therefore available after container recreation even when the PEM values
	// are removed from the deployment environment.
	if fileExists(certPath) && fileExists(keyPath) && fileExists(caPath) {
		cfg.TLSConfig.TLSEnabled = true
		cfg.TLSConfig.TLSCertFile = certPath
		cfg.TLSConfig.TLSKeyFile = keyPath
		cfg.TLSConfig.TLSCACertFile = caPath
		cfg.TLSConfig.TLSInsecureSkipVerify = false
	}
	return nil
}

func readEnvValueOrFile(valueEnv, fileEnv string) (string, error) {
	value := os.Getenv(valueEnv)
	file := strings.TrimSpace(os.Getenv(fileEnv))
	if value != "" && file != "" {
		return "", fmt.Errorf("set only one of %s or %s", valueEnv, fileEnv)
	}
	if file == "" {
		return value, nil
	}
	content, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		// A first-start secret file may be removed after bootstrap. In that case,
		// continue with the credentials already persisted under path.data.
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read value from %s: %w", fileEnv, err)
	}
	return string(content), nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func (m *ManagedModule) Start() error {
	return nil
}

func (m *ManagedModule) Stop() error {
	return nil
}
