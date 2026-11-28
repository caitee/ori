package main

import (
	"fmt"

	"ori/internal/channels"
	"ori/internal/config"

	"github.com/spf13/cobra"
)

var channelsCmd = &cobra.Command{
	Use:   "channels",
	Short: "Manage channels",
}

var channelsStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show channel status",
	Run:   runChannelsStatus,
}

var channelsLoginCmd = &cobra.Command{
	Use:   "login",
	Short: "Login to a channel",
	Run:   runChannelsLogin,
}

func init() {
	channelsCmd.AddCommand(channelsStatusCmd)
	channelsCmd.AddCommand(channelsLoginCmd)
}

func runChannelsStatus(cmd *cobra.Command, args []string) {
	cfg, err := config.Load("")
	if err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), err)
		return
	}

	fmt.Println("Channel Status")
	fmt.Println("==============")
	fmt.Println()

	for _, ch := range channels.Setups(cfg.Channels, nil) {
		status := "✗"
		if ch.Enabled {
			status = "✓"
		}
		fmt.Printf("%s: %s\n", ch.Adapter.DisplayName(), status)
	}
}

func runChannelsLogin(cmd *cobra.Command, args []string) {
	fmt.Println("Channel login not implemented")
	fmt.Println("Use 'ori gateway' to start the gateway with channel support")
}
