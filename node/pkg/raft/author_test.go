package raft

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A custom message (trigger, price data, price fix, proof) reaches its handler
// only if its SentFrom is the signed author: handlers trust SentFrom (#2870).
func TestForgedCustomMessageDropped(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	node := newSilenceTestNode(ctx, t)
	leader, rogue := testPeerID(t), testPeerID(t)
	var handled []MessageType
	node.HandleCustomMessage = func(_ context.Context, msg Message) error {
		handled = append(handled, msg.Type)
		return nil
	}

	for _, msgType := range []MessageType{"trigger", "priceData", "priceFix", "proof"} {
		handled = nil
		require.NoError(t, node.handleFrom(ctx, Message{Type: msgType, SentFrom: leader}, rogue))
		assert.Empty(t, handled, "forged message handled")
		require.NoError(t, node.handleFrom(ctx, Message{Type: msgType, SentFrom: leader}, leader))
		assert.Equal(t, []MessageType{msgType}, handled)
	}
}
