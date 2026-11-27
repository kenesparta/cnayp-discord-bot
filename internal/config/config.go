// Package config loads and validates the bot configuration from the process
// environment. It is read once at startup and never mutated afterwards, and it
// is the only package that reads the environment.
//
// The one image runs as two Lambda functions (personal-infra §5.24), and
// BOT_MODE says which: "interactions" answers the slash commands Discord
// delivers over HTTPS, "announce" performs the scheduled runs. Each mode
// requires only what it uses, so the interactions function holds no secret.
package config

import (
	"crypto/ed25519"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/kenesparta/cnayp-discord-bot/internal/awsapi"
	"github.com/kenesparta/cnayp-discord-bot/internal/discord"
	"github.com/kenesparta/cnayp-discord-bot/internal/passkana"
)

// Environment variables read by [Load].
const (
	EnvMode            = "BOT_MODE"
	EnvLogLevel        = "LOG_LEVEL"
	EnvPublicKey       = "DISCORD_PUBLIC_KEY"
	EnvDiscordToken    = "DISCORD_TOKEN"
	EnvGuildID         = "DISCORD_GUILD_ID"
	EnvEventsChannelID = "DISCORD_EVENTS_CHANNEL_ID"
	EnvStateTable      = "STATE_TABLE"
	// The vault's two settings, named as passkana's vault-client names them.
	// Neither is a secret.
	EnvPasskanaProfile = "PASSKANA_PROFILE"
	EnvPasskanaURL     = "PASSKANA_URL"
)

// Environment variables the platform sets rather than personal-infra.
const (
	// EnvAdapterPort is the port the Lambda Web Adapter forwards requests to.
	EnvAdapterPort = "AWS_LWA_PORT"
	// EnvPort is the conventional fallback, for running the image elsewhere.
	EnvPort = "PORT"
	// EnvLambdaFunction is set in every Lambda execution environment.
	EnvLambdaFunction = "AWS_LAMBDA_FUNCTION_NAME"
	// The execution role's credentials and the region, also set by Lambda.
	EnvAccessKeyID     = "AWS_ACCESS_KEY_ID"
	EnvSecretAccessKey = "AWS_SECRET_ACCESS_KEY"
	EnvSessionToken    = "AWS_SESSION_TOKEN"
	EnvRegion          = "AWS_REGION"
)

// A Mode is which of the two functions this process is.
type Mode string

// The modes.
const (
	// ModeInteractions answers the interactions Discord sends to the Function
	// URL. It needs the application's public key and nothing secret.
	ModeInteractions Mode = "interactions"
	// ModeAnnounce performs the runs the schedule invokes, and registers the
	// slash commands when asked. It holds the bot token and the state table.
	ModeAnnounce Mode = "announce"
)

// Config holds every value the bot needs to start.
type Config struct {
	Mode Mode
	// Addr is where the HTTP server listens: ":" and the Web Adapter's port.
	Addr string
	// LogLevel is the minimum level the default logger emits.
	LogLevel slog.Level

	// PublicKey verifies that an interaction came from Discord. Interactions
	// mode only.
	PublicKey ed25519.PublicKey

	// DiscordToken authenticates the bot's REST calls. Announce mode only, and
	// only off Lambda: in production it is empty, and Passkana says where the
	// token is loaded from.
	DiscordToken string
	// Passkana is the vault the token is loaded from when PASSKANA_PROFILE is
	// prod, which it must be on Lambda (personal-infra §5.23, §5.24). Nil when
	// the token came from the environment.
	Passkana *passkana.Endpoint
	// GuildID scopes slash-command registration to a single guild, where new
	// commands appear immediately. Empty registers them globally instead, which
	// Discord may take up to an hour to propagate.
	GuildID string
	// EventsChannelID is the channel the bot announces upcoming cloud native
	// events in. Empty leaves the announcer switched off; command registration
	// still works.
	EventsChannelID string
	// StateTable is the DynamoDB table holding the announcer's records. Empty
	// keeps them in memory, which only makes sense off Lambda.
	StateTable string
	// Region is StateTable's. Credentials sign the calls to it and to Passkana.
	Region      string
	Credentials awsapi.Credentials
}

// Load reads the configuration from the environment. It returns an error when a
// required variable is missing or a value cannot be parsed.
func Load() (Config, error) {
	return load(os.Getenv)
}

func load(getenv func(string) string) (Config, error) {
	cfg := Config{Mode: Mode(getenv(EnvMode)), LogLevel: slog.LevelInfo}
	if raw := getenv(EnvLogLevel); raw != "" {
		if err := cfg.LogLevel.UnmarshalText([]byte(strings.ToUpper(raw))); err != nil {
			return Config{}, fmt.Errorf("parse %s %q: %w", EnvLogLevel, raw, err)
		}
	}

	port := firstOf(getenv(EnvAdapterPort), getenv(EnvPort), "8080")
	if !isDigits(port) {
		return Config{}, fmt.Errorf("port %q is not a number", port)
	}
	cfg.Addr = ":" + port

	onLambda := getenv(EnvLambdaFunction) != ""
	switch cfg.Mode {
	case ModeInteractions:
		key, err := discord.ParsePublicKey(getenv(EnvPublicKey))
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", EnvPublicKey, err)
		}
		cfg.PublicKey = key
	case ModeAnnounce:
		if err := loadAnnounce(&cfg, getenv, onLambda); err != nil {
			return Config{}, err
		}
	default:
		return Config{}, fmt.Errorf("%s is %q, want %q or %q", EnvMode, cfg.Mode, ModeInteractions, ModeAnnounce)
	}
	return cfg, nil
}

func loadAnnounce(cfg *Config, getenv func(string) string, onLambda bool) error {
	if err := loadToken(cfg, getenv, onLambda); err != nil {
		return err
	}

	cfg.GuildID = getenv(EnvGuildID)
	cfg.EventsChannelID = getenv(EnvEventsChannelID)
	// A channel id is a snowflake, and a malformed one is indistinguishable from
	// a working bot that never posts: every announcement would fail against a
	// channel that cannot exist. Catch it at startup instead.
	for name, id := range map[string]string{EnvGuildID: cfg.GuildID, EnvEventsChannelID: cfg.EventsChannelID} {
		if id != "" && !isDigits(id) {
			return fmt.Errorf("%s %q is not a Discord id", name, id)
		}
	}

	cfg.StateTable = getenv(EnvStateTable)
	if cfg.StateTable == "" && onLambda && cfg.EventsChannelID != "" {
		// In memory, every cold start would be a first run: it would seed
		// silently and announce nothing, every day, and look healthy doing it.
		return fmt.Errorf("%s is empty on Lambda: every run would be a first run and announce nothing", EnvStateTable)
	}
	if cfg.StateTable == "" && cfg.Passkana == nil {
		return nil
	}

	cfg.Region = getenv(EnvRegion)
	cfg.Credentials = awsapi.Credentials{
		AccessKeyID:     getenv(EnvAccessKeyID),
		SecretAccessKey: getenv(EnvSecretAccessKey),
		SessionToken:    getenv(EnvSessionToken),
	}
	if cfg.Credentials.AccessKeyID == "" || cfg.Credentials.SecretAccessKey == "" {
		return fmt.Errorf("%s and %s must be set: they sign the calls to the state table and to passkana", EnvAccessKeyID, EnvSecretAccessKey)
	}
	if cfg.StateTable != "" && cfg.Region == "" {
		return fmt.Errorf("%s is set, so %s must be too", EnvStateTable, EnvRegion)
	}
	return nil
}

// loadToken decides where the announcer's token comes from, the way
// passkana's vault-client decides for a Rust service: from passkana when
// PASSKANA_PROFILE is prod, which it must be on Lambda, and from the
// environment otherwise. Never from both, so a token left in a function's
// environment stops the start instead of silently winning.
func loadToken(cfg *Config, getenv func(string) string, onLambda bool) error {
	token := getenv(EnvDiscordToken)
	switch profile := getenv(EnvPasskanaProfile); profile {
	case "prod":
		if token != "" {
			return fmt.Errorf("%s is set and %s is prod: the token comes from passkana alone, so take it out of the environment", EnvDiscordToken, EnvPasskanaProfile)
		}
		endpoint, err := passkana.ParseEndpoint(getenv(EnvPasskanaURL))
		if err != nil {
			return fmt.Errorf("%s: %w", EnvPasskanaURL, err)
		}
		cfg.Passkana = &endpoint
		return nil
	case "", "local":
		if onLambda {
			return fmt.Errorf("%s is %q on Lambda: the announcer's token comes from passkana, so it must be prod", EnvPasskanaProfile, profile)
		}
		if token == "" {
			return fmt.Errorf("%s is empty", EnvDiscordToken)
		}
		cfg.DiscordToken = token
		return nil
	default:
		return fmt.Errorf("%s is %q, want prod or local", EnvPasskanaProfile, profile)
	}
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// isDigits reports whether s is a non-empty run of digits: the shape of a
// Discord id, and of a port.
func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
