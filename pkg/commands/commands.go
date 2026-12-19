package commands

import "github.com/spf13/cobra"

func AddCommands(topLevel *cobra.Command) {
	addChat(topLevel)
	addSetup(topLevel)
	addSession(topLevel)
	addVersion(topLevel)
	addPlugin(topLevel)
	addKey(topLevel)
	addProbe(topLevel)
	addWorkflow(topLevel)
	addExec(topLevel)
}
