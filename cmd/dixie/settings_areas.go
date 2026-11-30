package main

// System → Research areas (internal/web/areas_admin.go) on the running server: the install's profiles, and
// reopening the served areas (a change of modules applies without a restart: every area's server, job lanes and
// schedules are built again from profile.Load, which reads the override file) or adding one (the wizard's
// "Create these areas" step, setup.CreateAreas).

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"dixie/internal/config"
	"dixie/internal/profile"
	"dixie/internal/setup"
	"dixie/internal/web"
)

type areaControl struct {
	cfg    config.Config
	app    bool
	served func() []string                                 // the areas served now, the default first
	apply  func(ctx context.Context, names []string) error // serve exactly these from now on (applyAreas)
}

// offeredInSetup reads a profile's [app] offer_in_setup (default true): an area the setup wizard doesn't offer
// is listed as experimental.
func offeredInSetup(dir string) bool {
	if dir == "" {
		return true
	}
	var f struct {
		App struct {
			OfferInSetup *bool `toml:"offer_in_setup"`
		} `toml:"app"`
	}
	if _, err := toml.DecodeFile(filepath.Join(dir, "profile.toml"), &f); err != nil {
		return true
	}
	return f.App.OfferInSetup == nil || *f.App.OfferInSetup
}

func (c *areaControl) Profiles() []web.AreaProfile {
	served := map[string]bool{}
	for _, n := range c.served() {
		served[n] = true
	}
	var out []web.AreaProfile
	for _, n := range profile.Names(c.cfg) {
		if n == "flatline" && c.app {
			continue // the stock harness is not a research area of the app
		}
		ap := web.AreaProfile{Name: n, Title: strings.ToUpper(n), Served: served[n]}
		p, err := profile.Load(c.cfg, n)
		if err != nil {
			ap.Err = err.Error()
			out = append(out, ap)
			continue
		}
		ap.Title, ap.Subtitle, ap.Features = p.WebTitle(), p.Subtitle, p.Features
		ap.Database = p.Database
		if ap.Database == "" {
			ap.Database = c.cfg.DatabaseURL[strings.LastIndex(c.cfg.DatabaseURL, "/")+1:]
		}
		ap.ProfileFeatures, _ = profile.ProfileFeatures(c.cfg, n)
		_, ap.Overridden, _ = profile.OverrideFeatures(n)
		ap.Experimental = !offeredInSetup(p.Dir)
		out = append(out, ap)
	}
	return out
}

func (c *areaControl) Reload(ctx context.Context) error {
	names := c.served()
	if len(names) == 0 {
		return fmt.Errorf("no research area is served")
	}
	return c.apply(ctx, names)
}

func (c *areaControl) Create(ctx context.Context, name string) error {
	if _, err := profile.Load(c.cfg, name); err != nil {
		return err
	}
	names := c.served()
	for _, n := range names {
		if n == name {
			return fmt.Errorf("%s is set up already", name)
		}
	}
	return setup.CreateAreas(ctx, c.apply, append(names, name))
}
