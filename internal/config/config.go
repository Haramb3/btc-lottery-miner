package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime settings for the idle Bitcoin solo miner.
type Config struct {
	// Stratum solo pool settings
	StratumHost string
	StratumPort int
	StratumPass string
	SuggestDiff float64
	BTCAddress  string
	WorkerName  string
	OfflineMode bool

	// Idle mining performance settings
	Threads   int
	DutyCycle int // 1-100 percentage of CPU time actively hashing

	// Telegram bot settings
	TelegramBotToken string
	TelegramChatID   int64
	TelegramEnabled  bool

	// Notification settings
	ReportInterval     time.Duration
	BestNotifyCooldown time.Duration
	MinNotifyDiff      float64
	NotifyPoolEvents   bool
	NotifyNewJobs      bool
	NotifyBlockSummary bool

	// Persistence
	StateFile string
}

// Load reads an optional .env file (without overriding existing env vars),
// then populates Config from environment variables with sensible defaults.
func Load(envPath string) (Config, error) {
	if envPath != "" {
		if err := loadDotEnv(envPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return Config{}, fmt.Errorf("load %s: %w", envPath, err)
		}
	}

	defaultThreads := 1
	if n := runtime.NumCPU(); n > 2 {
		defaultThreads = n / 2
	}

	cfg := Config{
		StratumHost:        getEnv("STRATUM_HOST", "solo.ckpool.org"),
		StratumPort:        getEnvInt("STRATUM_PORT", 3333),
		StratumPass:        getEnv("STRATUM_PASSWORD", "x"),
		SuggestDiff:        getEnvFloat("STRATUM_SUGGEST_DIFF", 1),
		BTCAddress:         strings.TrimSpace(getEnv("BTC_ADDRESS", "")),
		WorkerName:         strings.TrimSpace(getEnv("WORKER_NAME", "idle-miner")),
		OfflineMode:        getEnvBool("OFFLINE_MODE", false),
		Threads:            getEnvInt("MINER_THREADS", defaultThreads),
		DutyCycle:          getEnvInt("MINER_DUTY_CYCLE", 25),
		TelegramBotToken:   strings.TrimSpace(getEnv("TELEGRAM_BOT_TOKEN", "")),
		TelegramChatID:     getEnvInt64("TELEGRAM_CHAT_ID", 0),
		ReportInterval:     getEnvDuration("REPORT_INTERVAL", 24*time.Hour),
		BestNotifyCooldown: getEnvDuration("BEST_NOTIFY_COOLDOWN", 5*time.Minute),
		MinNotifyDiff:      getEnvFloat("MIN_NOTIFY_DIFF", 1.0),
		NotifyPoolEvents:   getEnvBool("NOTIFY_POOL_EVENTS", true),
		NotifyNewJobs:      getEnvBool("NOTIFY_NEW_JOBS", false),
		NotifyBlockSummary: getEnvBool("NOTIFY_BLOCK_SUMMARY", false),
		StateFile:          getEnv("STATE_FILE", "miner_state.json"),
	}

	if cfg.Threads < 1 {
		cfg.Threads = 1
	}
	if maxCPU := runtime.NumCPU() * 2; maxCPU > 0 && cfg.Threads > maxCPU {
		cfg.Threads = maxCPU
	}
	if cfg.DutyCycle < 1 {
		cfg.DutyCycle = 1
	}
	if cfg.DutyCycle > 100 {
		cfg.DutyCycle = 100
	}
	if cfg.ReportInterval < 10*time.Second {
		cfg.ReportInterval = 10 * time.Second
	}
	if cfg.BestNotifyCooldown < 5*time.Second {
		cfg.BestNotifyCooldown = 5 * time.Second
	}
	if cfg.MinNotifyDiff < 0 {
		cfg.MinNotifyDiff = 0
	}
	if cfg.WorkerName == "" {
		cfg.WorkerName = "idle-miner"
	}

	if !cfg.OfflineMode {
		if cfg.BTCAddress == "" {
			return Config{}, errors.New("BTC_ADDRESS is required unless OFFLINE_MODE=true")
		}
		if cfg.StratumHost == "" || cfg.StratumPort <= 0 || cfg.StratumPort > 65535 {
			return Config{}, fmt.Errorf("invalid stratum endpoint %q:%d", cfg.StratumHost, cfg.StratumPort)
		}
	} else if cfg.BTCAddress == "" {
		cfg.BTCAddress = "OFFLINE_SIMULATION"
	}

	if cfg.TelegramBotToken != "" && cfg.TelegramChatID != 0 {
		cfg.TelegramEnabled = true
	} else if (cfg.TelegramBotToken != "") != (cfg.TelegramChatID != 0) {
		return Config{}, errors.New("set both TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID (or leave both empty to run without Telegram)")
	}

	return cfg, nil
}

// WorkerUsername returns the Stratum login username ("<address>.<worker>").
func (c Config) WorkerUsername() string {
	return c.BTCAddress + "." + c.WorkerName
}

// StratumAddr returns host:port.
func (c Config) StratumAddr() string {
	return fmt.Sprintf("%s:%d", c.StratumHost, c.StratumPort)
}

func loadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if key == "" {
			continue
		}
		// Strip matching surrounding quotes.
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, val)
		}
	}
	return scanner.Err()
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return strings.TrimSpace(v)
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	v := getEnv(key, "")
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func getEnvInt64(key string, fallback int64) int64 {
	v := getEnv(key, "")
	if v == "" {
		return fallback
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return fallback
	}
	return n
}

func getEnvFloat(key string, fallback float64) float64 {
	v := getEnv(key, "")
	if v == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return fallback
	}
	return f
}

func getEnvBool(key string, fallback bool) bool {
	v := strings.ToLower(getEnv(key, ""))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func getEnvDuration(key string, fallback time.Duration) time.Duration {
	v := getEnv(key, "")
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fallback
	}
	return d
}
