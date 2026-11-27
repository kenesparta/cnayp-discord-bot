// Command bot runs the cnayp Discord bot as one of its two Lambda functions,
// chosen by BOT_MODE (internal/config).
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	// The event calendars name their time zones by IANA id, including legacy
	// aliases such as US/Eastern and Asia/Calcutta, and the binary ships on a
	// scratch-like base image that carries no zone database of its own. Embedding
	// the standard library's copy makes the lookup work the same everywhere
	// rather than only where the base image happens to help.
	_ "time/tzdata"

	"github.com/kenesparta/cnayp-discord-bot/internal/announce"
	"github.com/kenesparta/cnayp-discord-bot/internal/awsapi"
	"github.com/kenesparta/cnayp-discord-bot/internal/bot"
	"github.com/kenesparta/cnayp-discord-bot/internal/command"
	"github.com/kenesparta/cnayp-discord-bot/internal/config"
	"github.com/kenesparta/cnayp-discord-bot/internal/discord"
	"github.com/kenesparta/cnayp-discord-bot/internal/events"
	"github.com/kenesparta/cnayp-discord-bot/internal/passkana"
	"github.com/kenesparta/cnayp-discord-bot/internal/state"
)

// The bot's app in passkana's vault.yaml, and the key of its token there.
const (
	vaultApp      = "cnayp_discord_bot"
	vaultTokenKey = "DISCORD_TOKEN"
)

func main() {
	if err := run(); err != nil {
		slog.Error("bot stopped", "error", err)
		os.Exit(1)
	}
}

// run holds everything main would otherwise do, so that deferred calls run and
// only main decides the exit code.
func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(logger)

	// Lambda sends SIGTERM when it retires an execution environment.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Built before the port opens, so that a token passkana does not give
	// stops the start, and not the first run an hour later.
	handler, err := handlerFor(ctx, cfg, logger)
	if err != nil {
		return err
	}

	logger.Info("bot listening", "mode", cfg.Mode, "addr", cfg.Addr)
	return bot.Serve(ctx, cfg.Addr, handler)
}

// handlerFor builds what the mode serves, and nothing of the other mode: the
// interactions function never sees the token, and never serves /events.
func handlerFor(ctx context.Context, cfg config.Config, logger *slog.Logger) (http.Handler, error) {
	switch cfg.Mode {
	case config.ModeInteractions:
		handler, err := bot.Interactions(cfg.PublicKey, command.All(), logger)
		if err != nil {
			return nil, fmt.Errorf("build the interactions handler: %w", err)
		}
		return handler, nil
	case config.ModeAnnounce:
		token, err := tokenOf(ctx, cfg, logger)
		if err != nil {
			return nil, err
		}
		client := discord.NewClient(token)
		var store announce.Store
		if cfg.StateTable != "" {
			store = state.NewTable(awsapi.NewDynamoDB(cfg.Region, cfg.Credentials), cfg.StateTable)
		} else {
			logger.Warn("the announcer's records are in memory: every start is a first run")
			store = state.NewMemory()
		}
		announcer := announce.New(events.New(logger), client, store, cfg.EventsChannelID, logger)
		registrar := bot.NewRegistrar(client, cfg.GuildID, command.All(), logger)
		return bot.Events(announcer, registrar, logger), nil
	default:
		return nil, fmt.Errorf("mode %q has no handler", cfg.Mode)
	}
}

// tokenOf is the announcer's token: loaded from passkana in production, once,
// with the execution role's credentials, or taken from the environment off
// Lambda.
func tokenOf(ctx context.Context, cfg config.Config, logger *slog.Logger) (string, error) {
	if cfg.Passkana == nil {
		return cfg.DiscordToken, nil
	}
	params, err := passkana.New(*cfg.Passkana, cfg.Credentials, logger).Load(ctx, vaultApp)
	if err != nil {
		return "", fmt.Errorf("load the token from passkana: %w", err)
	}
	token, err := params.Secure(vaultTokenKey)
	if err != nil {
		return "", fmt.Errorf("read the token from passkana: %w", err)
	}
	return token, nil
}
