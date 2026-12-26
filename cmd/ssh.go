package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/quaywin/agys/pkg/mcp"
	"github.com/quaywin/agys/pkg/mcpssh"
	"github.com/quaywin/agys/pkg/profile"
	"github.com/spf13/cobra"
)

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\n\r\"'\\$`<>|&;()") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func parseSSHArgs(args []string) (server, remotePath, profileName string, agyArgs []string) {
	server = args[0]
	remaining := args[1:]
	if len(remaining) > 0 {
		first := remaining[0]
		if strings.HasPrefix(first, "/") || strings.HasPrefix(first, "~") || strings.HasPrefix(first, "./") || strings.Contains(first, "/") {
			remotePath = first
			remaining = remaining[1:]
		}
	}

	if len(remaining) > 0 {
		first := remaining[0]
		if !strings.HasPrefix(first, "-") {
			exists, _, _ := profile.Exists(first)
			if profile.IsAuto(first) || exists {
				profileName = first
				agyArgs = remaining[1:]
			} else if remotePath == "" {
				remotePath = first
				remaining = remaining[1:]
				if len(remaining) > 0 && !strings.HasPrefix(remaining[0], "-") {
					profileName = remaining[0]
					agyArgs = remaining[1:]
				} else {
					agyArgs = remaining
				}
			} else {
				profileName = first
				agyArgs = remaining[1:]
			}
		} else {
			agyArgs = remaining
		}
	}

	return server, remotePath, profileName, agyArgs
}

func ensureNoServerFlag(args []string) []string {
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--no-server" {
			return args
		}
	}
	return append([]string{"--no-server"}, args...)
}

func buildSSHMcpServerEntry(name, selfExe, host, remotePath, controlPath string) mcp.McpServerEntry {
	mcpArgs := []string{"mcp-ssh", "--host", host}
	if controlPath != "" {
		mcpArgs = append(mcpArgs, "--control-path", controlPath)
	}
	if remotePath != "" {
		mcpArgs = append(mcpArgs, "--cwd", remotePath)
	}
	return mcp.McpServerEntry{
		Name:    name,
		Command: selfExe,
		Args:    mcpArgs,
	}
}

var sshCmd = &cobra.Command{
	Use:               "ssh <server> [remote_path] [profile_name] -- [agy_commands]",
	Short:             "Run agy locally connected to a remote server via built-in MCP SSH",
	SilenceUsage:      true,
	ValidArgsFunction: CompleteSSHArgs,
	Long: `Runs agy locally with your chosen profile while connecting to a remote host over system OpenSSH
(ControlMaster multiplexing) through the built-in pure Go MCP SSH server (agys mcp-ssh).

Nothing is installed on the remote host, no OAuth tokens leave your machine, and no reverse proxy
tunnel is opened back to localhost/LAN. Exposes ssh_exec, ssh_read_file, ssh_edit_file, ssh_write_file,
ssh_list_dir, and ssh_search directly inside the local session (keeping Herdr sidebar and /profile-* switching).

Examples:
  agys ssh user@remote-server
  agys ssh user@remote-server work
  agys ssh user@remote-server /var/www/myproject work
  agys ssh user@remote-server /var/www/myproject work -- --dangerously-skip-permissions
`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		server, remotePath, profileName, agyArgs := parseSSHArgs(args)
		if err := mcpssh.ValidateHost(server); err != nil {
			return err
		}

		// Resolve profile locally (defaults to auto, matching previous agys ssh behavior).
		targetProfile, err := resolveTargetProfile(cmd.Context(), profileName, resolveProfileOpts{
			defaultToAuto: true,
			autoLabel:     "local profile",
			notFoundFmt:   "local profile %q does not exist. Use `agys add %s` to create it first",
		})
		if err != nil {
			return err
		}

		// Pre-warm an interactive ControlMaster socket so password, passphrase, 2FA,
		// and host-key prompts complete in the terminal before launching agy.
		controlDir, controlPath, err := mcpssh.CreateControlDir()
		if err != nil {
			return err
		}
		defer os.RemoveAll(controlDir)

		if remotePath != "" {
			fmt.Fprintf(os.Stderr, "[agys] Connecting to %s (%s) via MCP SSH (zero remote install, zero token sync)...\n", server, remotePath)
		} else {
			fmt.Fprintf(os.Stderr, "[agys] Connecting to %s via MCP SSH (zero remote install, zero token sync)...\n", server)
		}
		if err := mcpssh.StartControlMaster(cmd.Context(), server, controlPath); err != nil {
			return err
		}
		defer mcpssh.StopControlMaster(server, controlPath)

		selfExe, err := os.Executable()
		if err != nil || selfExe == "" {
			selfExe = "agys"
		}
		mcpEntry := buildSSHMcpServerEntry(mcp.NewEphemeralSSHMcpName(), selfExe, server, remotePath, controlPath)

		// Pass SSH context so Herdr displays the remote host and run.go prints `agys ssh ...` on exit.
		prevServer, hadServer := os.LookupEnv("AGYS_SSH_SERVER")
		prevPath, hadPath := os.LookupEnv("AGYS_SSH_PATH")
		_ = os.Setenv("AGYS_SSH_SERVER", server)
		if remotePath != "" {
			_ = os.Setenv("AGYS_SSH_PATH", remotePath)
		} else {
			_ = os.Unsetenv("AGYS_SSH_PATH")
		}
		defer func() {
			if hadServer {
				_ = os.Setenv("AGYS_SSH_SERVER", prevServer)
			} else {
				_ = os.Unsetenv("AGYS_SSH_SERVER")
			}
			if hadPath {
				_ = os.Setenv("AGYS_SSH_PATH", prevPath)
			} else {
				_ = os.Unsetenv("AGYS_SSH_PATH")
			}
		}()

		prevEphemeral := activeEphemeralMcp
		activeEphemeralMcp = &mcpEntry
		defer func() {
			activeEphemeralMcp = prevEphemeral
		}()

		agyArgs = ensureNoServerFlag(agyArgs)
		return runWithProfileAndDir(cmd, targetProfile, agyArgs, "")
	},
}

func init() {
	sshCmd.DisableFlagParsing = false
	rootCmd.AddCommand(sshCmd)
}
