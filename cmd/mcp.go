package cmd

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

var (
	mcpListAll    bool
	mcpListShared bool
	mcpSyncAll    bool

	mcpAddProfile string
	mcpAddAll     bool
	mcpAddForce   bool
	mcpAddURL     string
	mcpAddType    string
	mcpAddEnv     []string
	mcpAddHeaders []string

	mcpRemoveProfile string
	mcpRemoveAll     bool

	mcpDoctorAll     bool
	mcpDoctorShared  bool
	mcpDoctorTimeout string
)

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Manage and synchronize MCP (Model Context Protocol) servers across profiles",
	Long: `Manage MCP servers across Antigravity profiles.

By default "add" registers a server in the shared registry (~/.agys/mcp_shared.json);
agys merges it into every profile's mcp_config.json at launch (run/auto/gui).
Use -p/--profile or -a/--all to write directly into specific profiles instead —
locally added servers are never overwritten by the shared registry.`,
}

// commandContext returns the command's context, defaulting to background when
// the command was invoked without cobra's Execute plumbing.
func commandContext(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

// resolveMcpProfile mirrors the list/sync resolution: empty or "auto" falls
// back to the current profile, and an auto current profile selects the best
// quota-aware profile.
func resolveMcpProfile(cmd *cobra.Command, target string) (string, error) {
	if target == "" || profile.IsAuto(target) {
		current, err := profile.GetCurrent()
		if err != nil {
			return "", err
		}
		if profile.IsAuto(current) || target == "auto" {
			best, _, err := profile.SelectBestProfile(commandContext(cmd))
			if err != nil {
				return "", err
			}
			return best, nil
		} else if current != "" {
			return current, nil
		}
		return "", fmt.Errorf("no profile specified and no default profile set")
	}
	return target, nil
}

var mcpListCmd = &cobra.Command{
	Use:               "list [profile_name]",
	Aliases:           []string{"ls"},
	Short:             "List configured MCP servers: the shared registry and a profile's effective set",
	ValidArgsFunction: CompleteProfileNames,
	RunE: func(cmd *cobra.Command, args []string) error {
		if mcpListShared {
			return printSharedSection()
		}

		if mcpListAll {
			profiles, err := profile.List()
			if err != nil {
				return err
			}
			if len(profiles) == 0 {
				fmt.Println("No profiles configured.")
				return nil
			}
			for _, p := range profiles {
				servers, err := profile.ReadMcpServers(p)
				if err != nil {
					fmt.Printf("● Profile %q: Error reading MCP servers: %v\n", p, err)
					continue
				}
				printProfileServers(p, servers)
			}
			return nil
		}

		targetProfile := ""
		if len(args) > 0 {
			targetProfile = args[0]
		}
		resolved, err := resolveMcpProfile(cmd, targetProfile)
		if err != nil {
			// No default profile set — still show the shared registry.
			fmt.Printf("\033[1;33m!\033[0m %v — pass a profile name to see its effective set.\n", err)
			return printSharedSection()
		}

		// Read the registry once and hand both printers their data.
		shared, err := profile.ReadSharedMcpServers()
		if err != nil {
			return err
		}
		printSharedServers(shared)
		effective, sharedOwned, err := profile.EffectiveMcpServers(resolved)
		if err != nil {
			return err
		}
		printEffectiveServers(resolved, effective, sharedOwned)
		return nil
	},
}

var mcpSyncCmd = &cobra.Command{
	Use:               "sync <src_profile> [target_profile]",
	Short:             "Synchronize mcp_config.json from a source profile to target profile or all profiles",
	ValidArgsFunction: CompleteProfileNames,
	Args:              cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		srcProfile := args[0]
		resolved, err := resolveMcpProfile(cmd, srcProfile)
		if err != nil {
			return err
		}
		srcProfile = resolved

		if mcpSyncAll || len(args) == 1 {
			synced, err := profile.SyncMcpConfigToAll(srcProfile)
			if err != nil {
				return fmt.Errorf("failed to sync MCP config to all profiles: %w", err)
			}
			if len(synced) == 0 {
				fmt.Printf("[agys] No other profiles to synchronize from %q.\n", srcProfile)
				return nil
			}
			fmt.Printf("[agys] Successfully synchronized MCP config from %q to %d profile(s): %s\n",
				srcProfile, len(synced), strings.Join(synced, ", "))
			return nil
		}

		targetProfile := args[1]
		if err := profile.SyncMcpConfig(srcProfile, targetProfile); err != nil {
			return fmt.Errorf("failed to sync MCP config from %q to %q: %w", srcProfile, targetProfile, err)
		}

		fmt.Printf("[agys] Successfully synchronized MCP config from %q to %q.\n", srcProfile, targetProfile)
		return nil
	},
}

var mcpAddCmd = &cobra.Command{
	Use:   "add <name> [-- command args...]",
	Short: "Add an MCP server to the shared registry (or a specific profile with -p/-a)",
	Long: `Add a stdio MCP server (command after "--") or a remote HTTP/SSE server (--url).

Without -p/-a the server goes into the shared registry and agys merges it into
every profile's mcp_config.json at launch. Flags like -p/--profile must appear
before "--"; everything after it is passed to the server.

Examples:
  agys mcp add chrome-devtools -- npx -y chrome-devtools-mcp@latest
  agys mcp add linear --url https://mcp.linear.app/sse --header "Authorization: Bearer TOKEN"
  agys mcp add fetch --url https://fetch.example.com/mcp --type http -f
  agys mcp add sqlite -p work -- uvx mcp-server-sqlite --db-path ./data.db
  agys mcp add docs -a -- npx -y @modelcontextprotocol/server-fetch`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		dashIndex := cmd.ArgsLenAtDash()
		name := args[0]

		var commandTokens []string
		if dashIndex >= 0 {
			if dashIndex != 1 {
				return fmt.Errorf("only the server name may appear before \"--\"")
			}
			commandTokens = args[1:]
		}

		if len(commandTokens) == 0 && mcpAddURL == "" {
			return fmt.Errorf("specify a stdio command after \"--\" (e.g. agys mcp add %s -- npx -y server) or a remote URL with --url", name)
		}
		if len(commandTokens) > 0 && mcpAddURL != "" {
			return fmt.Errorf("cannot combine a stdio command with --url; pick one transport")
		}
		if mcpAddType != "" && mcpAddType != "http" && mcpAddType != "sse" {
			return fmt.Errorf("invalid --type %q (allowed: http, sse)", mcpAddType)
		}

		env, err := parseKeyValueFlags(mcpAddEnv, "--env", "=")
		if err != nil {
			return err
		}
		headers, err := parseKeyValueFlags(mcpAddHeaders, "--header", ":")
		if err != nil {
			return err
		}

		entry := profile.McpServerEntry{
			Name:    name,
			Env:     env,
			Headers: headers,
		}
		if len(commandTokens) > 0 {
			entry.Command = commandTokens[0]
			entry.Args = commandTokens[1:]
		}
		if mcpAddURL != "" {
			entry.URL = mcpAddURL
			entry.Type = mcpAddType
		}

		// Default: the shared registry, merged into every profile at launch.
		if mcpAddProfile == "" && !mcpAddAll {
			if err := profile.AddSharedMcpServer(entry, mcpAddForce); err != nil {
				return err
			}
			fmt.Printf("\033[1;32m✓\033[0m Added MCP server \033[1;37m%q\033[0m (%s) to the shared registry\n",
				entry.Name, entry.Transport())
			fmt.Printf("  \033[90m➜ %s\033[0m\n", entry.Summary())
			fmt.Printf("  \033[90mMerged into every profile automatically at launch (agys run/auto/gui).\033[0m\n")
			if collisions, collisionErr := profile.LocallyOwnedMcpServerProfiles(entry.Name); collisionErr == nil && len(collisions) > 0 {
				fmt.Printf("  \033[1;33m!\033[0m %d profile(s) own a local %q server which is never overwritten: %s\n",
					len(collisions), entry.Name, strings.Join(collisions, ", "))
				fmt.Printf("     \033[90mRemove them with: agys mcp remove %s -a\033[0m\n", entry.Name)
			}
			return nil
		}

		targets, err := resolveMcpTargets(cmd, mcpAddProfile, mcpAddAll)
		if err != nil {
			return err
		}

		succeeded := 0
		var lastErr error
		for _, target := range targets {
			updated, err := profile.AddMcpServer(target, entry, mcpAddForce)
			if err != nil {
				fmt.Printf("\033[1;31m✗\033[0m Profile %q: %v\n", target, err)
				lastErr = err
				continue
			}
			succeeded++
			action := "Added"
			if updated {
				action = "Updated (overwrote existing entry for)"
			}
			fmt.Printf("\033[1;32m✓\033[0m %s MCP server \033[1;37m%q\033[0m (%s) in profile \033[1;34m%q\033[0m\n",
				action, entry.Name, entry.Transport(), target)
			fmt.Printf("  \033[90m➜ %s\033[0m\n", entry.Summary())
		}
		if succeeded == 0 && lastErr != nil {
			return lastErr
		}
		return nil
	},
}

var mcpRemoveCmd = &cobra.Command{
	Use:               "remove <name>",
	Aliases:           []string{"rm", "delete"},
	Short:             "Remove an MCP server from the shared registry (or from profiles with -p/-a)",
	ValidArgsFunction: CompleteMcpServerNames,
	Args:              cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]

		// Default: remove from the shared registry; profiles clean up at next launch.
		if mcpRemoveProfile == "" && !mcpRemoveAll {
			if err := profile.RemoveSharedMcpServer(name); err != nil {
				return err
			}
			fmt.Printf("\033[1;32m✓\033[0m Removed MCP server \033[1;37m%q\033[0m from the shared registry\n", name)
			fmt.Printf("  \033[90mProfiles drop it automatically at their next launch.\033[0m\n")
			return nil
		}

		targets, err := resolveMcpTargets(cmd, mcpRemoveProfile, mcpRemoveAll)
		if err != nil {
			return err
		}

		removed := 0
		for _, target := range targets {
			if err := profile.RemoveMcpServer(target, name); err != nil {
				if mcpRemoveAll {
					fmt.Printf("\033[1;33m!\033[0m Profile %q: %v\n", target, err)
					continue
				}
				return err
			}
			removed++
			fmt.Printf("\033[1;32m✓\033[0m Removed MCP server \033[1;37m%q\033[0m from profile \033[1;34m%q\033[0m\n", name, target)
		}
		if removed == 0 {
			return fmt.Errorf("server %q was not removed from any profile", name)
		}
		return nil
	},
}

var mcpDoctorCmd = &cobra.Command{
	Use:     "doctor [profile_name]",
	Aliases: []string{"check", "health"},
	Short:   "Health-check MCP servers with a real handshake (initialize + tools/list)",
	Long: `Probe the MCP servers a profile will run with (shared registry + local config):
stdio servers are spawned and taken through the MCP initialize handshake, remote
servers are probed via streamable HTTP with an SSE fallback. Reports server
name, version, tool count and round-trip latency.`,
	ValidArgsFunction: CompleteProfileNames,
	RunE: func(cmd *cobra.Command, args []string) error {
		timeout, err := time.ParseDuration(mcpDoctorTimeout)
		if err != nil || timeout <= 0 {
			return fmt.Errorf("invalid --timeout %q (e.g. 10s, 500ms)", mcpDoctorTimeout)
		}

		if mcpDoctorShared {
			shared, readErr := profile.ReadSharedMcpServers()
			if readErr != nil {
				return readErr
			}
			if len(shared) == 0 {
				fmt.Printf("\n\033[90m(Shared MCP registry is empty — %s)\033[0m\n", sharedRegistryPathHint())
				return nil
			}
			fmt.Printf("\n\033[1;36m[agys]\033[0m \033[1;37mProbing shared MCP servers (timeout %s)...\033[0m\n", timeout)
			healthy, failed := probeAndReport(commandContext(cmd), "Shared registry", shared, timeout)
			printHealthSummary("shared MCP server(s)", healthy, failed)
			return nil
		}

		var targetProfiles []string
		if mcpDoctorAll {
			targetProfiles, err = profile.List()
			if err != nil {
				return err
			}
			if len(targetProfiles) == 0 {
				fmt.Println("No profiles configured.")
				return nil
			}
		} else {
			targetProfile := ""
			if len(args) > 0 {
				targetProfile = args[0]
			}
			resolved, resolveErr := resolveMcpProfile(cmd, targetProfile)
			if resolveErr != nil {
				return resolveErr
			}
			targetProfiles = []string{resolved}
		}

		probeCtx := commandContext(cmd)
		fmt.Printf("\n\033[1;36m[agys]\033[0m \033[1;37mProbing MCP servers (timeout %s)...\033[0m\n", timeout)

		healthy, failed := 0, 0
		for _, p := range targetProfiles {
			servers, _, readErr := profile.EffectiveMcpServers(p)
			if readErr != nil {
				fmt.Printf("\n\033[1;34m● Profile %q\033[0m\n  \033[1;31m✗\033[0m Error reading MCP servers: %v\n", p, readErr)
				failed++
				continue
			}
			if len(servers) == 0 {
				fmt.Printf("\n\033[1;34m● Profile %q\033[0m\n  \033[90m(No MCP servers configured)\033[0m\n", p)
				continue
			}
			h, f := probeAndReport(probeCtx, fmt.Sprintf("Profile %q", p), servers, timeout)
			healthy += h
			failed += f
		}

		printHealthSummary("MCP server(s)", healthy, failed)
		return nil
	},
}

// probeAndReport probes the servers and prints one report section. Returns
// the healthy/failed counts.
func probeAndReport(ctx context.Context, label string, servers []profile.McpServerEntry, timeout time.Duration) (healthy, failed int) {
	fmt.Printf("\n\033[1;34m● %s\033[0m (%d MCP server(s))\n", label, len(servers))
	results := profile.CheckMcpServers(ctx, servers, timeout, 4)
	for _, r := range results {
		printMcpHealthResult(r)
		if r.OK {
			healthy++
		} else {
			failed++
		}
	}
	return healthy, failed
}

// printHealthSummary prints the aggregate probe verdict.
func printHealthSummary(label string, healthy, failed int) {
	fmt.Println()
	if failed == 0 {
		fmt.Printf("\033[1;32m✓ All %d %s healthy!\033[0m\n\n", healthy, label)
	} else {
		fmt.Printf("\033[1;31m✗ %d of %d %s failed the health check.\033[0m\n\n", failed, healthy+failed, label)
	}
}

func printMcpHealthResult(r profile.McpHealthResult) {
	transport := r.Entry.Transport()
	status := ""
	if r.OK {
		parts := []string{transport, fmt.Sprintf("%dms", r.LatencyMs)}
		if r.ServerName != "" {
			identified := r.ServerName
			if r.Version != "" {
				identified += " v" + r.Version
			}
			parts = append(parts, identified)
		} else if r.Detail != "" {
			parts = append(parts, r.Detail)
		}
		if r.Tools >= 0 {
			parts = append(parts, fmt.Sprintf("%d tool(s)", r.Tools))
		}
		status = strings.Join(parts, " · ")
		fmt.Printf("  \033[1;32m✓\033[0m \033[1;37m%-20s\033[0m \033[90m%s\033[0m\n", r.Entry.Name, status)
	} else {
		fmt.Printf("  \033[1;31m✗\033[0m \033[1;37m%-20s\033[0m \033[90m%s · %s\033[0m\n", r.Entry.Name, transport, r.Detail)
	}
	fmt.Printf("      \033[90m➜ %s\033[0m\n", r.Entry.Summary())
}

// parseKeyValueFlags turns repeated "KEY=VALUE" (or "KEY: VALUE") flags into a map.
func parseKeyValueFlags(items []string, flagName, separator string) (map[string]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(items))
	for _, item := range items {
		key, value, found := strings.Cut(item, separator)
		key = strings.TrimSpace(key)
		if !found || key == "" {
			return nil, fmt.Errorf("invalid %s value %q (expected KEY%sVALUE)", flagName, item, separator)
		}
		out[key] = strings.TrimSpace(value)
	}
	return out, nil
}

// resolveMcpTargets returns the explicit profile, the resolved current profile,
// or all configured profiles when allProfiles is set.
func resolveMcpTargets(cmd *cobra.Command, profileFlag string, allProfiles bool) ([]string, error) {
	if allProfiles {
		profiles, err := profile.List()
		if err != nil {
			return nil, err
		}
		if len(profiles) == 0 {
			return nil, fmt.Errorf("no profiles configured")
		}
		return profiles, nil
	}
	resolved, err := resolveMcpProfile(cmd, profileFlag)
	if err != nil {
		return nil, err
	}
	return []string{resolved}, nil
}

func sharedRegistryPathHint() string {
	path, err := profile.GetSharedMcpConfigPath()
	if err != nil {
		return "~/.agys/mcp_shared.json"
	}
	return path
}

// printMcpServerRow renders one server row; tail is appended inside the dim
// span (e.g. " · shared").
func printMcpServerRow(s profile.McpServerEntry, tail string) {
	fmt.Printf("  \033[1;32m✓\033[0m \033[1;37m%-20s\033[0m \033[90m➜ %-5s %s%s%s\033[0m\n",
		s.Name, s.Transport(), s.Summary(), serverExtraSuffix(s), tail)
}

// printSharedServers renders the shared registry section.
func printSharedServers(servers []profile.McpServerEntry) {
	fmt.Printf("\n\033[1;34m● Shared registry\033[0m \033[90m(%d MCP server(s) — merged into every profile at launch · %s)\033[0m\n",
		len(servers), sharedRegistryPathHint())
	if len(servers) == 0 {
		fmt.Printf("  \033[90m(Empty — add servers with \"agys mcp add <name> -- <command>\")\033[0m\n")
		return
	}
	for _, s := range servers {
		printMcpServerRow(s, "")
	}
}

// printSharedSection renders the shared block for the list views.
func printSharedSection() error {
	shared, err := profile.ReadSharedMcpServers()
	if err != nil {
		return err
	}
	printSharedServers(shared)
	return nil
}

// printEffectiveServers renders what a profile will run with after launch
// merge. sharedOwned (from EffectiveMcpServers) tags registry-owned entries.
func printEffectiveServers(profileName string, servers []profile.McpServerEntry, sharedOwned map[string]bool) {
	fmt.Printf("\n\033[1;34m● Profile %q\033[0m \033[90m(effective set — %d MCP server(s))\033[0m\n", profileName, len(servers))
	if len(servers) == 0 {
		fmt.Printf("  \033[90m(No MCP servers configured in %s)\033[0m\n", profile.GetMcpConfigPath(filepathProfilePlaceholder(profileName)))
		return
	}
	for _, s := range servers {
		source := "local"
		if sharedOwned[s.Name] {
			source = "shared"
		}
		printMcpServerRow(s, " · "+source)
	}
}

// serverExtraSuffix describes env/header counts for a server entry.
func serverExtraSuffix(s profile.McpServerEntry) string {
	extra := ""
	if len(s.Env) > 0 {
		extra += fmt.Sprintf(" · %d env", len(s.Env))
	}
	if len(s.Headers) > 0 {
		extra += fmt.Sprintf(" · %d header(s)", len(s.Headers))
	}
	return extra
}

// printProfileServers renders a profile's raw local config (list -a view).
func printProfileServers(profileName string, servers []profile.McpServerEntry) {
	fmt.Printf("\n\033[1;34m● Profile %q\033[0m (%d MCP server(s))\n", profileName, len(servers))
	if len(servers) == 0 {
		fmt.Printf("  \033[90m(No MCP servers configured in %s)\033[0m\n", profile.GetMcpConfigPath(filepathProfilePlaceholder(profileName)))
		return
	}
	for _, s := range servers {
		printMcpServerRow(s, "")
	}
}

func filepathProfilePlaceholder(profileName string) string {
	dir, err := profile.GetProfileDir(profileName)
	if err != nil {
		return profileName
	}
	return dir
}

// registerMcpAddFlags binds the add-command flags. Factored out so tests can
// build a fresh command instance (pflag never resets ArgsLenAtDash between parses).
func registerMcpAddFlags(c *cobra.Command) {
	c.Flags().StringVarP(&mcpAddProfile, "profile", "p", "", "Target profile (defaults to current/auto)")
	c.Flags().BoolVarP(&mcpAddAll, "all", "a", false, "Add the server to all configured profiles")
	c.Flags().BoolVarP(&mcpAddForce, "force", "f", false, "Overwrite the server if it already exists")
	c.Flags().StringVar(&mcpAddURL, "url", "", "Remote server URL (HTTP streamable or SSE)")
	c.Flags().StringVar(&mcpAddType, "type", "", "Remote transport hint: http or sse")
	c.Flags().StringArrayVar(&mcpAddEnv, "env", nil, "Environment variable for stdio servers, repeatable (KEY=VALUE)")
	c.Flags().StringArrayVar(&mcpAddHeaders, "header", nil, "HTTP header for remote servers, repeatable (\"Key: Value\")")
}

// registerMcpRemoveFlags binds the remove-command flags.
func registerMcpRemoveFlags(c *cobra.Command) {
	c.Flags().StringVarP(&mcpRemoveProfile, "profile", "p", "", "Target profile (defaults to current/auto)")
	c.Flags().BoolVarP(&mcpRemoveAll, "all", "a", false, "Remove the server from all configured profiles")
}

func init() {
	mcpListCmd.Flags().BoolVarP(&mcpListAll, "all", "a", false, "List each profile's local mcp_config.json (no shared view)")
	mcpListCmd.Flags().BoolVarP(&mcpListShared, "shared", "s", false, "List only the shared MCP registry")

	registerMcpAddFlags(mcpAddCmd)
	registerMcpRemoveFlags(mcpRemoveCmd)

	mcpDoctorCmd.Flags().BoolVarP(&mcpDoctorAll, "all", "a", false, "Health-check MCP servers across all configured profiles")
	mcpDoctorCmd.Flags().BoolVarP(&mcpDoctorShared, "shared", "s", false, "Health-check only the shared MCP registry")
	mcpDoctorCmd.Flags().StringVar(&mcpDoctorTimeout, "timeout", "10s", "Per-server probe timeout (e.g. 10s, 500ms)")

	mcpCmd.AddCommand(mcpListCmd)
	mcpCmd.AddCommand(mcpSyncCmd)
	mcpCmd.AddCommand(mcpAddCmd)
	mcpCmd.AddCommand(mcpRemoveCmd)
	mcpCmd.AddCommand(mcpDoctorCmd)
	rootCmd.AddCommand(mcpCmd)
}
