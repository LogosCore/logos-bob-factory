// Command bob-factory is BOB (Body Opponent Bag): a bare factory that
// registers with core, says hello, keeps heartbeating, and builds dummy
// minions (build.go). It is the dummy the factory contracts are worked out
// against.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/logoscore/logos-golang-factory-core/pkg/factory"
	"github.com/logoscore/logos-golang-module-core/pkg/lifecycle"
	"github.com/logoscore/logos-golang-module-core/pkg/logging"
	"github.com/logoscore/logos-golang-module-core/pkg/logstream"
	"github.com/logoscore/logos-golang-module-core/pkg/module"
)

// version is reported at registration; set with -ldflags "-X main.version=...".
var version = "dev"

// devCommands are subcommands only a development build (-tags dev) has
// (devbuild_dev.go); the image's binary has none.
var devCommands = map[string]func(args []string) error{}

func main() {
	if len(os.Args) > 1 {
		if cmd, ok := devCommands[os.Args[1]]; ok {
			if err := cmd(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "bob-factory:", err)
				os.Exit(1)
			}
			return
		}
	}
	instance := env("FACTORY_ID", "bob-local")

	// Logs go to stderr (LOG_FORMAT) at the managed log_level, and to core's
	// live log tail (which can ask for debug on its own) through the hub.
	var level slog.LevelVar
	logs := logstream.New(instance)
	logger, err := logging.New(os.Getenv("LOG_FORMAT"), os.Stderr, &level, logs)
	if err != nil {
		log.Fatalf("logging: %v", err)
	}
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	slog.Info("hello from BOB, the factory punching bag", "instance", instance, "version", version)
	b := &bob{minionSrc: env("MINION_SRC", defaultMinionSrc)}
	mgmtSrv, err := newManagement(b, &level)
	if err != nil {
		fatal("management", "err", err)
	}
	broker, err := amqpURL()
	if err != nil {
		fatal("config", "err", err)
	}
	schema := buildSchema
	err = factory.Run(ctx, factory.Config{
		Config: module.Config{
			AMQPURL: broker,
			Identity: lifecycle.Identity{
				ModuleName:  "bob",
				Instance:    instance,
				Version:     version,
				Description: "BOB: bare factory that builds dummy minions",
				Icon:        icon,
				IconLight:   iconLight,
			},
			// factory-core adds the builds section; the live log tail is
			// served on the same rpc_queue.
			Management: mgmtSrv,
			Logs:       logs,
		},
		Build: &schema,
		// A development instance: core builds on it only the builds pinned
		// to it (FACTORY_DEV=true).
		Dev:                 envBool("FACTORY_DEV"),
		Builder:             b,
		MaxConcurrentBuilds: 4,
		// The code of the schema's factory commands (build_info.go), which
		// BOB runs itself in every session of its builds.
		FactoryCommands: factoryCommands,
		// Builds fetch their files from core and upload the artifact to it:
		// core's own address, or its front (logos-nginx). Over HTTPS to a
		// self-signed core, module-core's LOGOS_CORE_* TLS settings.
		CoreURL: env("LOGOS_CORE_BASE_URL", "http://localhost:8002"),
	})
	if err != nil {
		fatal("control plane failed", "err", err)
	}
	slog.Info("bye")
}

// fatal logs at error level and exits. log.Fatal would go through slog's
// default handler at info level once slog.SetDefault has run.
func fatal(msg string, args ...any) {
	slog.Error(msg, args...)
	os.Exit(1)
}

// amqpURL is core's broker's: its user is logos-core's
// RABBITMQ_DEFAULT_USER; its password (RABBITMQ_DEFAULT_PASS) has no
// default that could fit.
func amqpURL() (string, error) {
	password := os.Getenv("RABBITMQ_PASSWORD")
	if password == "" {
		return "", errors.New("RABBITMQ_PASSWORD is required: core's broker password (logos-core's RABBITMQ_DEFAULT_PASS)")
	}
	u := url.URL{
		Scheme: "amqp",
		User:   url.UserPassword(env("RABBITMQ_USER", "logos"), password),
		Host:   net.JoinHostPort(env("RABBITMQ_HOST", "localhost"), env("RABBITMQ_PORT", "5672")),
		// amqp091 takes the vhost from the path minus its leading "/", so the
		// default "/" vhost becomes the path "//".
		Path: "/" + env("RABBITMQ_VHOST", "/"),
	}
	return u.String(), nil
}

// envBool reads a true/false setting: unset is false; one that does not
// read stops BOB rather than guess.
func envBool(key string) bool {
	v := os.Getenv(key)
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		fatal("config", "err", fmt.Errorf("%s: %q is not true or false", key, v))
	}
	return b
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
