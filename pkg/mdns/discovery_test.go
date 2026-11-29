package mdns

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Slow or sleepy (battery) HomeKit devices answer later than the default
// window: DiscoveryWithTimeout listens as long as it is told, the default
// without a timeout.
func TestDiscoveryWithTimeout(t *testing.T) {
	discover := func(timeout time.Duration) time.Duration {
		start := time.Now()
		// all entries are taken, the window ends the discovery
		err := DiscoveryWithTimeout(ServiceHAP, timeout, func(*ServiceEntry) bool { return false })
		require.NoError(t, err)
		return time.Since(start)
	}

	d := discover(500 * time.Millisecond)
	require.GreaterOrEqual(t, d, 500*time.Millisecond)
	require.Less(t, d, respTimeout)

	require.GreaterOrEqual(t, discover(0), respTimeout)
}
