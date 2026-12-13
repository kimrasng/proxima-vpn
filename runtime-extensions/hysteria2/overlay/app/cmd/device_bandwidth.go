package cmd

import (
	"fmt"
	"math"
	"strings"

	"github.com/apernet/hysteria/core/v2/server"
	"github.com/spf13/cobra"
)

func (c *serverConfig) fillDeviceBandwidth(hyConfig *server.Config) error {
	if len(c.ProximaDeviceRates) == 0 {
		return nil
	}
	if !strings.EqualFold(c.Auth.Type, "userpass") {
		return fmt.Errorf("proximaDeviceRates requires userpass authentication")
	}
	for id, mbps := range c.ProximaDeviceRates {
		if _, ok := c.Auth.UserPass[id]; !ok || mbps <= 0 || mbps > math.MaxInt32 {
			return fmt.Errorf("invalid proximaDeviceRates entry")
		}
	}
	hyConfig.DeviceBandwidth = server.NewDeviceBandwidth(c.ProximaDeviceRates)
	return nil
}

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use:   "device-bandwidth-capabilities",
		Short: "Print the device bandwidth capability",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "device-bandwidth-v1")
			return err
		},
	})
}
