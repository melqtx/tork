package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"

	"github.com/melqtx/tork/internal/config"
	"github.com/melqtx/tork/internal/sources"
)

func runSources(args []string) error {
	if len(args) > 0 && args[0] == "add" {
		return runSourcesAdd(args[1:])
	}
	return runSourcesList(args)
}

func runSourcesList(args []string) error {
	fs := flag.NewFlagSet("sources", flag.ContinueOnError)
	cfgDir := fs.String("config-dir", "", "config directory (default ~/.tork)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfigOpt(*cfgDir)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tTYPE\tSTATUS")
	for _, s := range sources.List(cfg) {
		st := "disabled"
		if s.Config.Enabled {
			st = "enabled"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.ID, s.Label, sources.Type(s.ID, s.Config), st)
	}
	return tw.Flush()
}

func runSourcesAdd(args []string) error {
	// Reorder flags ahead of positional arguments so both
	// `tork sources add --key K URL` and `tork sources add URL --key K` work.
	var flagArgs, posArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
			if !strings.Contains(a, "=") && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
		} else {
			posArgs = append(posArgs, a)
		}
	}
	fs := flag.NewFlagSet("sources add", flag.ContinueOnError)
	apiKey := fs.String("key", "", "Prowlarr, Jackett, or Torznab API key")
	cfgDir := fs.String("config-dir", "", "config directory (default ~/.tork)")
	if err := fs.Parse(append(flagArgs, posArgs...)); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return errors.New("usage: tork sources add <prowlarr|jackett|torznab URL> --key <api_key>")
	}
	rawURL := strings.TrimSpace(fs.Arg(0))

	cfg, err := loadConfigOpt(*cfgDir)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	items, backend, err := sources.DiscoverIndexers(ctx, cfg.ProxyHTTPClient(), rawURL, *apiKey)
	if err != nil {
		return err
	}
	res, err := sources.ImportIndexers(cfg, backend, items)
	if err != nil {
		return err
	}
	fmt.Printf("Imported from %s: %d added, %d updated\n", res.Backend, len(res.Added), len(res.Updated))
	for _, it := range res.Added {
		fmt.Printf("  + %-28s (%s)\n", it.Name, it.ID)
	}
	for _, it := range res.Updated {
		fmt.Printf("  ~ %-28s (%s)\n", it.Name, it.ID)
	}
	return nil
}

func loadConfigOpt(cfgDir string) (*config.Config, error) {
	if cfgDir != "" {
		return config.LoadFrom(cfgDir)
	}
	return config.Load()
}
