// Command my-mail is the service of the extension com.ctoup.my-mail: each
// person reads, answers and sends their own email in Office.
package main

import (
	"context"
	_ "embed"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	officeext "github.com/cto-up/office-ext-go"
)

//go:embed extension.json
var manifest []byte

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, log); err != nil {
		log.Error("the service stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, log *slog.Logger) error {
	cfg, err := officeext.ConfigFromEnv(ctx, manifest, migrations...)
	if err != nil {
		return err
	}
	cfg.Logger = log
	if cfg.Providers, err = officeext.ProvidersFromEnv(signInScopes); err != nil {
		return err
	}
	db, err := openStore(cfg.Store)
	if err != nil {
		return err
	}
	return officeext.Serve(ctx, cfg, newService(db, log))
}
