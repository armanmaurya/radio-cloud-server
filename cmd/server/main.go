// Command server is the Radio Cloud backend.
//
//	server          run the API
//	server migrate  apply database migrations and exit
//
// In development, running the API applies migrations too. Elsewhere it does
// not, because several copies of the server may start at the same time.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/armanmaurya/InternetRadio-cloud/internal/admin"
	"github.com/armanmaurya/InternetRadio-cloud/internal/auth"
	"github.com/armanmaurya/InternetRadio-cloud/internal/config"
	"github.com/armanmaurya/InternetRadio-cloud/internal/database"
	"github.com/armanmaurya/InternetRadio-cloud/internal/devicepage"
	"github.com/armanmaurya/InternetRadio-cloud/internal/httpapi"
	"github.com/armanmaurya/InternetRadio-cloud/internal/library"
	"github.com/armanmaurya/InternetRadio-cloud/internal/mail"
	"github.com/armanmaurya/InternetRadio-cloud/migrations"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	onlyMigrate := len(args) == 1 && args[0] == "migrate"
	if len(args) > 0 && !onlyMigrate {
		return errors.New("usage: server [migrate]")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := openDatabase(ctx, cfg, onlyMigrate)
	if err != nil {
		return err
	}
	defer pool.Close()
	if onlyMigrate {
		return nil
	}

	var mailer mail.Mailer = mail.NewTerminal(os.Stdout)
	switch {
	case cfg.PrintEmails:
	case cfg.EmailProvider == config.Brevo:
		if mailer, err = mail.NewBrevo(cfg.BrevoAPIKey, cfg.EmailFrom); err != nil {
			return fmt.Errorf("EMAIL_FROM: %w", err)
		}
	default:
		mailer = mail.NewResend(cfg.ResendAPIKey, cfg.EmailFrom)
	}
	emailProvider := cmp.Or(map[bool]string{true: "terminal"}[cfg.PrintEmails], cfg.EmailProvider)
	slog.Info("email", "provider", emailProvider, "daily_limit", cfg.EmailDailyLimit)
	service := auth.NewService(pool, mailer, cfg.OTPSecret, cfg.EmailDailyLimit)
	if cfg.DevSigninCode != "" {
		service.AllowDevCode(cfg.DevSigninCode)
		slog.Warn("development sign-in code is accepted for every account", "addr", cfg.HTTPAddr)
	}

	clientIP := func(r *http.Request) netip.Addr { return httpapi.ClientIP(r, cfg.TrustedProxyHops) }
	var adminPages http.Handler
	if h := admin.New(admin.Options{
		DB:              pool,
		Auth:            service,
		Admins:          cfg.AdminEmails,
		Password:        cfg.AdminPassword,
		Secure:          cfg.Env != config.Development,
		ClientIP:        clientIP,
		Log:             slog.Default(),
		EmailProvider:   emailProvider,
		EmailDailyLimit: cfg.EmailDailyLimit,
	}); h != nil {
		adminPages = h
		slog.Info("admin pages enabled", "admins", len(cfg.AdminEmails))
	}
	handler := httpapi.New(httpapi.Options{
		Auth:       service,
		Library:    library.NewService(pool),
		Log:        slog.Default(),
		ProxyHops:  cfg.TrustedProxyHops,
		PublicURL:  cfg.PublicBaseURL,
		Admin:      adminPages,
		DevicePage: devicepage.New(service, clientIP, slog.Default()),
	})
	slog.Info("TV sign-in page", "url", cfg.PublicBaseURL+"/device")
	return serve(ctx, cfg.HTTPAddr, handler)
}

func openDatabase(ctx context.Context, cfg config.Config, migrate bool) (*pgxpool.Pool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	pool, err := database.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}
	if migrate || cfg.Env == config.Development {
		applied, err := database.Migrate(ctx, pool, migrations.Files)
		if err != nil {
			pool.Close()
			return nil, err
		}
		slog.Info("database migrated", "applied", applied)
	}
	return pool, nil
}

// serve runs the API until ctx is cancelled, then lets open requests finish.
func serve(ctx context.Context, addr string, handler http.Handler) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("listening", "addr", addr)

	select {
	case err := <-failed:
		return fmt.Errorf("listen: %w", err)
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	stopCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := srv.Shutdown(stopCtx); err != nil {
		return fmt.Errorf("shut down: %w", err)
	}
	return nil
}
