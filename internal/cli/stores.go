package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/mvanhorn/agentcookie/internal/chrome"
	"github.com/mvanhorn/agentcookie/internal/chromepaths"
)

// storesOnMacOS reports whether browser profile decryption (and therefore
// cookies --store) is supported on this platform. A seam so tests can verify
// Linux behavior on macOS.
var storesOnMacOS = func() bool { return runtime.GOOS == "darwin" }

var storesCmd = &cobra.Command{
	Use:   "stores",
	Short: "List the browser profile stores cookies --store accepts",
	Long: `stores lists every discovered browser profile store by the label
cookies --store accepts (browser/profile, e.g. dia/Profile 11). It only
discovers profile folders and never reads Safe Storage, so a consumer can find
which profile holds a session by trying each store in turn.

On Linux (where cookies --store is unsupported) or when sink.yaml sets
skip_chrome_sqlite, stores prints an empty list. Any ambiguous label shared by
multiple profile directories is omitted with a warning on stderr so every
printed label resolves to exactly one store.

  agentcookie stores
  agentcookie stores --json`,
	RunE: func(cmd *cobra.Command, args []string) error {
		labels, err := listUsableStores(cmd.ErrOrStderr())
		if err != nil {
			return fmt.Errorf("stores: %w", err)
		}
		if common.JSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(labels)
		}
		for _, l := range labels {
			fmt.Fprintln(cmd.OutOrStdout(), l)
		}
		return nil
	},
}

// listUsableStores returns the sorted unambiguous labels that cookies --store
// accepts on this machine, without touching Safe Storage.
func listUsableStores(warnOut io.Writer) ([]string, error) {
	if !storesOnMacOS() {
		return []string{}, nil
	}
	profileDir, err := profileReadGate()
	if errors.Is(err, errProfileReadsDisabled) {
		if warnOut != nil {
			fmt.Fprintf(warnOut, "agentcookie stores: %v\n", err)
		}
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	byLabel := map[string][]string{}
	for _, s := range chromepaths.DiscoverForConfig(profileDir).Stores {
		if _, err := chrome.LookupBrowser(s.Browser); err != nil {
			continue
		}
		lbl := storeLabel(s)
		byLabel[lbl] = append(byLabel[lbl], s.CookiesPath)
	}
	labels := []string{}
	for _, lbl := range slices.Sorted(maps.Keys(byLabel)) {
		paths := byLabel[lbl]
		if len(paths) > 1 {
			slices.Sort(paths)
			if warnOut != nil {
				fmt.Fprintf(warnOut, "agentcookie stores: omitting ambiguous store %q (%d matching profiles: %s)\n", lbl, len(paths), strings.Join(paths, ", "))
			}
			continue
		}
		labels = append(labels, lbl)
	}
	return labels, nil
}
