package configfetch

// Offchainer is a bundle entry that can be marked `"offchain": true`.
//
// An offchain config is fetched and aggregated by the node (prices and
// metrics), but not submitted onchain, not served by the DAL and not checked
// by the onchain and DAL checkers. Used to observe a new feed before release.
type Offchainer interface {
	IsOffchain() bool
}

// Onchain returns the entries not marked offchain, in order.
func Onchain[T Offchainer](entries []T) []T {
	out := make([]T, 0, len(entries))
	for _, e := range entries {
		if !e.IsOffchain() {
			out = append(out, e)
		}
	}
	return out
}
