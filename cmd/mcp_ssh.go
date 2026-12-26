package cmd

import (
	"os"
	"time"

	"github.com/quaywin/agys/pkg/mcpssh"
	"github.com/spf13/cobra"
)

var (
	mcpSSHHost        string
	mcpSSHCwd         string
	mcpSSHControlPath string
	mcpSSHTimeout     time.Duration
)

var mcpSSHCmd = &cobra.Command{
	Use:   "mcp-ssh",
	Short: "Run the built-in stdio MCP SSH server for remote file and command tools",
	Long: `Starts a pure Go stdio MCP server backed by system OpenSSH (ControlMaster multiplexing).
Exposes ssh_exec, ssh_read_file, ssh_edit_file, ssh_write_file, ssh_list_dir, and ssh_search
without installing anything on the remote host or sending OAuth tokens off this machine.`,
	SilenceUsage: true,
	// Never emit updater messages or launch background updates during stdio JSON-RPC sessions.
	PersistentPreRun: func(cmd *cobra.Command, args []string) {},
	Args:             cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := mcpssh.NewClient(mcpssh.Config{
			Host:           mcpSSHHost,
			DefaultCwd:     mcpSSHCwd,
			ControlPath:    mcpSSHControlPath,
			DefaultTimeout: mcpSSHTimeout,
		})
		if err != nil {
			return err
		}
		return mcpssh.NewServer(client).Serve(cmd.Context(), os.Stdin, os.Stdout)
	},
}

func init() {
	mcpSSHCmd.Flags().StringVar(&mcpSSHHost, "host", "", "Remote SSH host (e.g. user@host or ~/.ssh/config alias)")
	mcpSSHCmd.Flags().StringVar(&mcpSSHCwd, "cwd", "", "Default remote working directory")
	mcpSSHCmd.Flags().StringVar(&mcpSSHControlPath, "control-path", "", "OpenSSH ControlMaster socket path to reuse")
	mcpSSHCmd.Flags().DurationVar(&mcpSSHTimeout, "timeout", mcpssh.DefaultTimeout, "Default timeout per remote command")
	_ = mcpSSHCmd.MarkFlagRequired("host")
	rootCmd.AddCommand(mcpSSHCmd)
}
