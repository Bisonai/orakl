package common

import "context"

// SendFeedData sends fd to buffer, giving up once ctx is done: after a stop or
// refresh nothing drains the old buffer, so a bare send could block forever.
// It reports whether fd was sent.
func SendFeedData(ctx context.Context, buffer chan<- *FeedData, fd *FeedData) bool {
	select {
	case buffer <- fd:
		return true
	case <-ctx.Done():
		return false
	}
}
