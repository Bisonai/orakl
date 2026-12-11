package configfetch

// Offchainer is a bundle entry that can be marked `"offchain": true`.
//
// An offchain config is fetched and aggregated by the node (prices and
// metrics), but not submitted onchain, not served by the DAL and not expected
// by the DAL checker. Used to observe a new feed before release. The onchain
// checker still watches it if it has a contract, so flagging a released feed
// by mistake shows up as a stale feed.
type Offchainer interface {
	IsOffchain() bool
}

// IsOnchain reports whether e is not marked offchain (for configreload Keep).
func IsOnchain[T Offchainer](e T) bool { return !e.IsOffchain() }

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
