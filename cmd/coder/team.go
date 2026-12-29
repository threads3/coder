package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/team"
	"github.com/threads3/coder/internal/workspace"
)

type teamRuntime struct {
	home   string
	server *team.Server
}

// Only a host operator can create a team, configure federation, approve Git
// sources or recover a local account. These actions have no browser routes.
func teamCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	const usage = "usage: coder team init|add-space|serve|recover [--home <dedicated-directory>] [options]"
	fail := func(err error) int { return commandError(ctx, stderr, err) }
	if len(args) == 0 {
		return fail(errors.New(usage))
	}
	op := args[0]
	if op == "--help" || op == "-h" {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	f := flag.NewFlagSet("coder team "+op, flag.ContinueOnError)
	f.SetOutput(stderr)
	home := f.String("home", os.Getenv("CODER_TEAM_HOME"), "private team directory (default: ~/.local/state/coder-team)")
	var owner, oidcFile, identityFile, model, addr, cert, key string
	var workers int
	var cfg team.Config
	switch op {
	case "init", "add-space", "recover":
		if op == "recover" {
			f.StringVar(&owner, "account", "admin", "local login whose password must be reset")
		} else {
			f.StringVar(&owner, "owner", "admin", "local administrator login")
			f.StringVar(&cfg.Name, "name", "Coder", "team display name")
			if op == "init" {
				f.StringVar(&cfg.Origin, "origin", "http://127.0.0.1:7790", "canonical public origin without path")
			}
			f.Func("project", "allowed HTTPS Git clone URL, repeat for each repository", func(raw string) error {
				if directCloneURL(raw, true) != raw || raw == "" {
					return errors.New("invalid team project")
				}
				cfg.Projects = append(cfg.Projects, raw)
				return nil
			})
		}
	case "serve":
		f.StringVar(&addr, "addr", "", "direct listen address (default: configured origin)")
		f.StringVar(&identityFile, "identity-file", "", "private Coder account configuration file")
		f.StringVar(&oidcFile, "oidc-file", "", "private OIDC client configuration file")
		f.StringVar(&model, "model", "", "pin provider:name for all teams on this host (credentials stay per team)")
		f.IntVar(&workers, "workers", 2, "embedded task workers")
		f.StringVar(&cert, "tls-cert-file", "", "TLS server certificate")
		f.StringVar(&key, "tls-key-file", "", "private TLS key")
	default:
		return fail(errors.New(usage))
	}
	if err := f.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if f.NArg() != 0 {
		return fail(errors.New(usage))
	}
	if *home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return fail(err)
		}
		*home = filepath.Join(user, ".local", "state", "coder-team")
	}
	dir, err := filepath.Abs(*home)
	if err != nil {
		return fail(err)
	}
	if op == "init" {
		if err := team.Init(dir, cfg, owner); err != nil {
			return fail(err)
		}
	} else {
		store, err := team.Open(dir)
		if err != nil {
			return fail(err)
		}
		defer store.Close()
		unlock, err := workspace.LockProvisioningCache(ctx, dir, "teamserver")
		if err != nil {
			return fail(fmt.Errorf("team home unavailable; stop any other team server first: %w", err))
		}
		defer unlock()
		if op == "add-space" {
			if store.Config.Space != "" {
				return fail(errors.New("use the primary team home"))
			}
			hub := &spaceHub{root: filepath.Join(dir, "spaces")}
			if err := hub.privateRoot(true); err != nil {
				return fail(err)
			}
			b := make([]byte, 16)
			rand.Read(b)
			cfg.Space = hex.EncodeToString(b)
			cfg.Origin = store.Config.Origin
			child := filepath.Join(hub.root, cfg.Space)
			if err := team.Init(child, cfg, owner); err != nil {
				return fail(err)
			}
			fmt.Fprintf(stdout, "Space %s is ready. Serve the primary team with Coder accounts enabled and use the private link in %q within 24 hours.\n", cfg.Space, team.InvitePath(child, owner))
			return 0
		}
		if op == "serve" {
			if store.Config.Space != "" {
				return fail(errors.New("this space is managed by its Coder host; start coder serve there"))
			}
			if workers < 1 {
				return fail(errors.New("team service requires embedded workers"))
			}
			public, _ := url.Parse(store.Config.Origin)
			port := public.Port()
			if port == "" {
				port = "443"
				if public.Scheme == "http" {
					port = "80"
				}
			}
			if addr == "" {
				addr = net.JoinHostPort(public.Hostname(), port)
			}
			_, portBound, err := net.SplitHostPort(addr)
			if err != nil || portBound != port || public.Scheme == "http" && addr != net.JoinHostPort(public.Hostname(), port) ||
				(cert != "") != (public.Scheme == "https") {
				return fail(errors.New("team listener must match the configured origin, port and TLS mode"))
			}
			if err = validateServiceListenConfig(addr, cert, key, ""); err != nil {
				return fail(err)
			}
			config, err := t3.LoadServiceStoreConfig(dir)
			if err != nil || config.Backend != t3.ServiceStoreBackendSQLite {
				return fail(errors.New("team service requires its own SQLite task store"))
			}
			h, err := team.NewServer(ctx, store, oidcFile)
			if err != nil {
				return fail(err)
			}
			defer h.Close()
			return serveConfigured(ctx, []string{"--addr", addr, "--model", model, "--workers", strconv.Itoa(workers), "--tls-cert-file", cert, "--tls-key-file", key,
				"--identity-file", identityFile, "--issue-poll-interval", "0", "--browser-approval", "off", "--approve-mode", "ask"}, stdout, stderr, &teamRuntime{dir, h})
		}
		if err = store.Recover(owner); err != nil {
			return fail(err)
		}
		if store.Config.Space != "" {
			fmt.Fprintf(stdout, "Restart the original coder serve host and open the private link in %q within 24 hours. Keep this file secret.\n", team.InvitePath(dir, owner))
			return 0
		}
	}
	fmt.Fprintf(stdout, "Team account %q is ready to activate. Start coder team serve --home %q and open the private link stored in %q within 24 hours. Keep this file secret.\n", owner, dir, team.InvitePath(dir, owner))
	return 0
}
