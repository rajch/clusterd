package cmd

import (
	"github.com/spf13/cobra"
)

var rootCmd = &cobra.Command{
	Use:   "clusterdctl",
	Short: "Control the clusterd network daemon",
}

func Execute() {
	_ = rootCmd.Execute()
}
