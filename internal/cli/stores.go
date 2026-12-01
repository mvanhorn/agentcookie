package cli

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/spf13/cobra"

	"github.com/mvanhorn/agentcookie/internal/chromepaths"
	"github.com/mvanhorn/agentcookie/internal/config"
)

var storesCmd = &cobra.Command{
	Use:   "stores",
	Short: "List the browser profile stores cookies --store accepts",
	Long: `stores lists every discovered browser profile store by the label
cookies --store accepts (browser/profile, e.g. dia/Profile 11). It only
discovers profile folders and never reads Safe Storage, so a consumer can find
which profile holds a session by trying each store in turn.

  agentcookie stores
  agentcookie stores --json`,
	RunE: func(cmd *cobra.Command, args []string) error {
		labels := storeLabels()
		if common.JSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(labels)
		}
		for _, l := range labels {
			fmt.Fprintln(cmd.OutOrStdout(), l)
		}
		return nil
	},
}

// storeLabels returns the sorted labels of every discovered profile store,
// including a configured CDP profile dir.
func storeLabels() []string {
	profileDir := ""
	if cfg, _ := config.LoadSink(common.ConfigDir); cfg != nil {
		profileDir = cfg.CDP.ProfileDir
	}
	labels := []string{}
	for _, s := range chromepaths.DiscoverForConfig(profileDir).Stores {
		labels = append(labels, storeLabel(s))
	}
	sort.Strings(labels)
	return labels
}
