package config

import (
	"os"
	"strconv"
	"strings"

	"imap-sync/logger"

	"github.com/spf13/viper"
)

var log = logger.Log

type DatabaseConfig struct {
	AdminName    string `yaml:"adminName" mapstructure:"adminName"`
	AdminPass    string `yaml:"adminPass" mapstructure:"adminPass"`
	DatabasePath string `yaml:"databasePath" mapstructure:"databasePath"`
}

type SourceAndDestinationConfig struct {
	SourceServer      string `yaml:"SourceServer" mapstructure:"SourceServer"`
	SourceMail        string `yaml:"SourceMail" mapstructure:"SourceMail"`
	DestinationServer string `yaml:"DestinationServer" mapstructure:"DestinationServer"`
	DestinationMail   string `yaml:"DestinationMail" mapstructure:"DestinationMail"`
}

type EmailConfig struct {
	SMTPHost     string `yaml:"SMTPHost" mapstructure:"SMTPHost"`
	SMTPPort     string `yaml:"SMTPPort" mapstructure:"SMTPPort"`
	SMTPFrom     string `yaml:"SMTPFrom" mapstructure:"SMTPFrom"`
	SMTPUser     string `yaml:"SMTPUser" mapstructure:"SMTPUser"`
	SMTPPassword string `yaml:"SMTPPassword" mapstructure:"SMTPPassword"`
}

type RateLimitConfig struct {
	LoginMaxPerIP      int `yaml:"loginMaxPerIP" mapstructure:"loginMaxPerIP"`
	LoginMaxPerAccount int `yaml:"loginMaxPerAccount" mapstructure:"loginMaxPerAccount"`
	WindowMinutes      int `yaml:"windowMinutes" mapstructure:"windowMinutes"`
}

type ServerConfig struct {
	ReadTimeoutSeconds  int `yaml:"readTimeoutSeconds" mapstructure:"readTimeoutSeconds"`
	WriteTimeoutSeconds int `yaml:"writeTimeoutSeconds" mapstructure:"writeTimeoutSeconds"`
	IdleTimeoutSeconds  int `yaml:"idleTimeoutSeconds" mapstructure:"idleTimeoutSeconds"`
	MaxConcurrentSyncs  int `yaml:"maxConcurrentSyncs" mapstructure:"maxConcurrentSyncs"`
}

type Config struct {
	Language             string                     `yaml:"language" mapstructure:"language"`
	Port                 string                     `yaml:"port" mapstructure:"port"`
	TrustedProxies       []string                   `yaml:"trustedProxies" mapstructure:"trustedProxies"`
	DatabaseInfo         DatabaseConfig             `yaml:"databaseInfo" mapstructure:"databaseInfo"`
	SourceAndDestination SourceAndDestinationConfig `yaml:"sourceAndDestination" mapstructure:"sourceAndDestination"`
	Email                EmailConfig                `yaml:"email" mapstructure:"email"`
	RateLimit            RateLimitConfig            `yaml:"rateLimit" mapstructure:"rateLimit"`
	Server               ServerConfig               `yaml:"server" mapstructure:"server"`
}

var Conf Config
var configFilePath string

func SetConfigPath(path string) {
	configFilePath = path
}

func ParseConfig() {
	if configFilePath == "" {
		configFilePath = "/etc/monomail-sync.yml"
	}

	setDefaults()

	if _, err := os.Stat(configFilePath); os.IsNotExist(err) {
		log.Warnf("Config file not found, using defaults: %v", err)
		applyEnvOverrides()
		normalizeConfig()
		return
	}

	v := viper.New()
	v.SetConfigFile(configFilePath)
	v.SetConfigType("yaml")

	if err := v.ReadInConfig(); err != nil {
		log.Warnf("Error reading config file, using defaults: %v", err)
		applyEnvOverrides()
		normalizeConfig()
		return
	}

	if err := v.Unmarshal(&Conf); err != nil {
		log.Warnf("Error decoding config file, using defaults: %v", err)
	}

	applyEnvOverrides()
	normalizeConfig()
}

func IsDefaultAdminCredentials() bool {
	return Conf.DatabaseInfo.AdminName == "admin" && Conf.DatabaseInfo.AdminPass == "admin"
}

func setDefaults() {
	Conf = Config{
		Language:       "en",
		Port:           "8000",
		TrustedProxies: nil,
		DatabaseInfo: DatabaseConfig{
			AdminName:    "admin",
			AdminPass:    "admin",
			DatabasePath: "./db.db",
		},
		SourceAndDestination: SourceAndDestinationConfig{
			SourceServer:      "imap.example.com",
			SourceMail:        "@example.com",
			DestinationServer: "imap.example.com",
			DestinationMail:   "@example.com",
		},
		RateLimit: RateLimitConfig{
			LoginMaxPerIP:      20,
			LoginMaxPerAccount: 10,
			WindowMinutes:      5,
		},
		Server: ServerConfig{
			ReadTimeoutSeconds:  30,
			WriteTimeoutSeconds: 60,
			IdleTimeoutSeconds:  120,
			MaxConcurrentSyncs:  5,
		},
	}
}

func applyEnvOverrides() {
	if v := strings.TrimSpace(os.Getenv("MONOMAIL_SYNC_LANGUAGE")); v != "" {
		Conf.Language = v
	}
	if v := strings.TrimSpace(os.Getenv("MONOMAIL_SYNC_PORT")); v != "" {
		Conf.Port = v
	}
	if v := strings.TrimSpace(os.Getenv("MONOMAIL_SYNC_ADMIN_NAME")); v != "" {
		Conf.DatabaseInfo.AdminName = v
	}
	if v := os.Getenv("MONOMAIL_SYNC_ADMIN_PASS"); v != "" {
		Conf.DatabaseInfo.AdminPass = v
	}
	if v := strings.TrimSpace(os.Getenv("MONOMAIL_SYNC_DB_PATH")); v != "" {
		Conf.DatabaseInfo.DatabasePath = v
	}
	if v, ok := os.LookupEnv("MONOMAIL_SYNC_TRUSTED_PROXIES"); ok {
		Conf.TrustedProxies = parseCSVList(v)
	}
	if v := strings.TrimSpace(os.Getenv("MONOMAIL_SYNC_SMTP_HOST")); v != "" {
		Conf.Email.SMTPHost = v
	}
	if v := strings.TrimSpace(os.Getenv("MONOMAIL_SYNC_SMTP_PORT")); v != "" {
		Conf.Email.SMTPPort = v
	}
	if v := strings.TrimSpace(os.Getenv("MONOMAIL_SYNC_SMTP_FROM")); v != "" {
		Conf.Email.SMTPFrom = v
	}
	if v := strings.TrimSpace(os.Getenv("MONOMAIL_SYNC_SMTP_USER")); v != "" {
		Conf.Email.SMTPUser = v
	}
	if v := os.Getenv("MONOMAIL_SYNC_SMTP_PASSWORD"); v != "" {
		Conf.Email.SMTPPassword = v
	}
	if v := strings.TrimSpace(os.Getenv("MONOMAIL_SYNC_MAX_CONCURRENT_SYNCS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			Conf.Server.MaxConcurrentSyncs = n
		}
	}
}

func normalizeConfig() {
	lang := strings.ToLower(strings.TrimSpace(Conf.Language))
	if lang != "tr" && lang != "en" {
		lang = "en"
	}
	Conf.Language = lang

	if strings.TrimSpace(Conf.Port) == "" {
		Conf.Port = "8000"
	}
	if Conf.DatabaseInfo.AdminName == "" {
		Conf.DatabaseInfo.AdminName = "admin"
	}
	if Conf.DatabaseInfo.DatabasePath == "" {
		Conf.DatabaseInfo.DatabasePath = "./db.db"
	}
	if Conf.RateLimit.LoginMaxPerIP <= 0 {
		Conf.RateLimit.LoginMaxPerIP = 20
	}
	if Conf.RateLimit.LoginMaxPerAccount <= 0 {
		Conf.RateLimit.LoginMaxPerAccount = 10
	}
	if Conf.RateLimit.WindowMinutes <= 0 {
		Conf.RateLimit.WindowMinutes = 5
	}
	if Conf.Server.ReadTimeoutSeconds <= 0 {
		Conf.Server.ReadTimeoutSeconds = 30
	}
	if Conf.Server.WriteTimeoutSeconds <= 0 {
		Conf.Server.WriteTimeoutSeconds = 60
	}
	if Conf.Server.IdleTimeoutSeconds <= 0 {
		Conf.Server.IdleTimeoutSeconds = 120
	}
	if Conf.Server.MaxConcurrentSyncs <= 0 {
		Conf.Server.MaxConcurrentSyncs = 5
	}
}

func parseCSVList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
