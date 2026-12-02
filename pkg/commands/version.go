package commands

import (
	"fmt"

	"github.com/millken/deepai/pkg/config"
	"github.com/spf13/cobra"
)

// Version may be set at compile-time via -ldflags on either commands.Version
// or config.Version.
var Version string

func addVersion(topLevel *cobra.Command) {
	topLevel.AddCommand(&cobra.Command{
		Use:   "version",
		Short: `Print deepai version.`,
		Run: func(cmd *cobra.Command, args []string) {
			v := version()
			if v == "" {
				fmt.Println("could not determine build information")
			} else {
				fmt.Println(v)
			}
		},
	})
}

func version() string {
	if Version != "" && config.Version == "" {
		config.Version = Version
	}
	v := config.ResolveVersion()
	if Version == "" {
		Version = v
	}
	return v
}
