package cmd

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/glueops/gluekube-ssh/internal/autoglue"
	"github.com/glueops/gluekube-ssh/internal/config"
	"github.com/glueops/gluekube-ssh/internal/ui"
)

func (a *App) profileCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "profile",
		Short: "Manage the saved AutoGlue profiles (API key + endpoint)",
		Long: `Profiles live in ~/.config/autoglue-ssh/config.json (mode 0600), the file the bash
gluekube_ssh and the codespace's cde-init write. Every other command takes one with --profile.`,
	}
	c.AddCommand(a.profileListCmd(), a.profileAddCmd(), a.profileRemoveCmd())
	return c
}

// profileOut is a profile as printed: the API key is never part of it.
type profileOut struct {
	Name        string `json:"name"`
	APIEndpoint string `json:"api_endpoint"`
}

func (a *App) profileListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the saved profiles (never their API keys)",
		Args:  cobra.NoArgs,
		RunE: a.run(func(*cobra.Command, []string) error {
			st := a.store()
			f, err := st.Load()
			if err != nil {
				return err
			}
			out := make([]profileOut, 0, len(f.Profiles))
			rows := [][]string{}
			for _, p := range f.Profiles {
				out = append(out, profileOut{p.Name, p.APIEndpoint})
				rows = append(rows, []string{p.Name, p.APIEndpoint})
			}
			if a.opts().Output == "json" {
				return a.writeJSON(map[string]any{"profiles": out})
			}
			if len(rows) == 0 {
				a.printer().Note("no profiles in %s; add one with `gluekube-ssh profile add`", st.Path)
				return nil
			}
			a.table([]string{"NAME", "ENDPOINT"}, rows)
			return nil
		}),
	}
}

// endpointAlias turns the prod / nonprod shorthands into their URLs.
func endpointAlias(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "prod":
		return config.ProdEndpoint
	case "nonprod":
		return config.NonprodEndpoint
	}
	return s
}

func (a *App) profileAddCmd() *cobra.Command {
	var endpoint string
	var keyStdin, noVerify bool
	c := &cobra.Command{
		Use:   "add <name>",
		Short: "Save a profile after checking its API key with GET /me",
		Long: `Save a profile. The API key is read from stdin with --api-key-stdin, or asked for at a
terminal (nothing is echoed); it is never taken from a flag or the environment, so it does not
land in shell history or ps. The key is checked with GET /me and nothing is saved if the API
refuses it (--no-verify skips the check).

--endpoint is prod (` + config.ProdEndpoint + `), nonprod (` + config.NonprodEndpoint + `) or a URL.`,
		Example: `  gluekube-ssh profile add nonprod --endpoint nonprod --api-key-stdin < key.txt`,
		Args:    cobra.ExactArgs(1),
		RunE: a.run(func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if !config.ValidName(name) {
				return usage("profile name %q: use letters, digits, '.', '_' and '-' (starting with a letter or digit)", name)
			}
			if endpoint == "" {
				return usage("--endpoint is required (prod, nonprod or a URL like https://host/api/v1)")
			}
			ep, err := autoglue.NormalizeEndpoint(endpointAlias(endpoint))
			if err != nil {
				return usage("%v", err)
			}
			st := a.store()
			f, err := st.Load()
			if err != nil {
				return err
			}
			if _, ok := f.Find(name); ok {
				return usage("profile %q already exists: remove it first with `gluekube-ssh profile remove %s`", name, name)
			}

			key, err := a.readAPIKey(keyStdin)
			if err != nil {
				return err
			}
			verified := false
			if noVerify {
				a.printer().Warn("--no-verify: the API key was not checked")
			} else {
				c, err := autoglue.New(ep, key, "gluekube-ssh/"+a.Version)
				if err != nil {
					return err
				}
				if _, err := c.Me(cmd.Context()); err != nil {
					return fmt.Errorf("the API did not accept the key, nothing saved: %w", err)
				}
				verified = true
			}
			if err := f.Add(config.Profile{Name: name, APIKey: key, APIEndpoint: ep}); err != nil {
				return err
			}
			if err := st.Save(f); err != nil {
				return err
			}
			if a.opts().Output == "json" {
				return a.writeJSON(map[string]any{"name": name, "api_endpoint": ep, "verified": verified, "saved": true})
			}
			a.printer().Success("profile %q saved (%s)", name, ep)
			return nil
		}),
	}
	c.Flags().StringVar(&endpoint, "endpoint", "", "AutoGlue API: prod, nonprod or a URL (required)")
	c.Flags().BoolVar(&keyStdin, "api-key-stdin", false, "read the API key from stdin")
	c.Flags().BoolVar(&noVerify, "no-verify", false, "do not check the key with GET /me")
	return c
}

// readAPIKey reads the key from stdin (--api-key-stdin) or asks for it at a terminal.
func (a *App) readAPIKey(fromStdin bool) (string, error) {
	if fromStdin {
		b, err := io.ReadAll(io.LimitReader(a.In, 64<<10))
		if err != nil {
			return "", fmt.Errorf("read the API key from stdin: %w", err)
		}
		key := strings.TrimSpace(string(b))
		if key == "" {
			return "", usage("--api-key-stdin: stdin is empty")
		}
		return key, nil
	}
	if !a.Prompt.Interactive() {
		return "", usage("no terminal to ask for the API key: pass --api-key-stdin")
	}
	key, err := a.Prompt.Password("AutoGlue API key")
	if err != nil {
		return "", err
	}
	if key == "" {
		return "", ui.ErrDeclined
	}
	return key, nil
}

func (a *App) profileRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <name>",
		Short: "Delete a saved profile (asks first; --yes without a terminal)",
		Args:  cobra.ExactArgs(1),
		RunE: a.run(func(_ *cobra.Command, args []string) error {
			name := args[0]
			st := a.store()
			f, err := st.Load()
			if err != nil {
				return err
			}
			if _, ok := f.Find(name); !ok {
				return usage("profile %q not found (have: %s)", name, strings.Join(f.Names(), ", "))
			}
			if err := a.confirm(fmt.Sprintf("Delete profile %q?", name)); err != nil {
				return err
			}
			f.Remove(name)
			if err := st.Save(f); err != nil {
				return err
			}
			if a.opts().Output == "json" {
				return a.writeJSON(map[string]any{"name": name, "removed": true})
			}
			a.printer().Success("profile %q removed", name)
			return nil
		}),
	}
}
