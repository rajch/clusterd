package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/rajch/clusterd/pkg/network"
	"github.com/rajch/clusterd/pkg/state"
)

func init() {
	rootCmd.AddCommand(networkCmd)
	networkCmd.AddCommand(networkCreateCmd)
	networkCmd.AddCommand(networkListCmd)
	networkCmd.AddCommand(networkDeleteCmd)
	networkCmd.AddCommand(networkLeasesCmd)

	// network create flags
	networkCreateCmd.Flags().StringP("cluster", "c", "", "cluster ID (required)")
	networkCreateCmd.Flags().StringP("domain", "d", "", "DNS domain (optional; derived from cluster ID if omitted)")
	_ = networkCreateCmd.MarkFlagRequired("cluster")

	// network delete flags
	networkDeleteCmd.Flags().BoolP("force", "f", false, "force deletion even if network is active")

	// output flags on list and leases
	networkListCmd.Flags().StringP("output", "o", "table", "output format: table or json")
	networkLeasesCmd.Flags().StringP("output", "o", "table", "output format: table or json")
}

var networkCmd = &cobra.Command{
	Use:   "network",
	Short: "Manage cluster networks",
}

// ── network create ────────────────────────────────────────────────────────────

var networkCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a network for a cluster",
	RunE: func(cmd *cobra.Command, args []string) error {
		clusterID, _ := cmd.Flags().GetString("cluster")
		domain, _ := cmd.Flags().GetString("domain")

		rec, err := mgr.CreateNetwork(appContext(), network.CreateRequest{
			ClusterID: clusterID,
			Platform:  platformInt(),
			DNSDomain: domain,
		})
		if err != nil {
			return fmt.Errorf("create network: %w", err)
		}

		printNetworks([]state.NetworkRecord{*rec}, "table")
		return nil
	},
}

// ── network list ──────────────────────────────────────────────────────────────

var networkListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all networks",
	RunE: func(cmd *cobra.Command, args []string) error {
		format, _ := cmd.Flags().GetString("output")

		records, err := mgr.ListNetworks(appContext(), network.NetworkFilter{})
		if err != nil {
			return fmt.Errorf("list networks: %w", err)
		}

		printNetworks(records, format)
		return nil
	},
}

// ── network delete ────────────────────────────────────────────────────────────

var networkDeleteCmd = &cobra.Command{
	Use:   "delete <network-id>",
	Short: "Delete a network",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		force, _ := cmd.Flags().GetBool("force")
		id := args[0]

		if err := mgr.DeleteNetwork(appContext(), id, force); err != nil {
			return fmt.Errorf("delete network: %w", err)
		}
		fmt.Printf("deleted network %s\n", id)
		return nil
	},
}

// ── network leases ────────────────────────────────────────────────────────────

var networkLeasesCmd = &cobra.Command{
	Use:   "leases <network-id>",
	Short: "List DHCP leases for a network",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		format, _ := cmd.Flags().GetString("output")
		id := args[0]

		leases, err := mgr.ListLeases(appContext(), id)
		if err != nil {
			return fmt.Errorf("list leases: %w", err)
		}

		printLeases(leases, format)
		return nil
	},
}

// ── Output helpers ────────────────────────────────────────────────────────────

func printNetworks(records []state.NetworkRecord, format string) {
	if format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(records)
		return
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tCLUSTER\tCIDR\tGATEWAY\tBRIDGE\tSTATE")
	for _, r := range records {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			r.ID, r.ClusterID, r.CIDR, r.GatewayIP, r.BridgeName, stateString(r.State))
	}
	_ = w.Flush()
}

func printLeases(leases []state.LeaseRecord, format string) {
	if format == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(leases)
		return
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "MAC\tIP\tHOSTNAME\tEXPIRES")
	for _, l := range leases {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
			l.MACAddress, l.IPAddress, l.Hostname, l.ExpiresAt)
	}
	_ = w.Flush()
}

func stateString(s int32) string {
	switch s {
	case state.NetworkStateActive:
		return "active"
	case state.NetworkStateStopped:
		return "stopped"
	case state.NetworkStateError:
		return "error"
	default:
		return "unknown"
	}
}
