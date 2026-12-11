package cui

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoggedSourceHidesTokensAndSecrets(t *testing.T) {
	masked := maskQuery("nest:?client_id=id&client_secret=GOCSPX-abc&refresh_token=1//xyz&project_id=p#video=copy")
	require.Equal(t, "nest:?client_id=id&client_secret=***&refresh_token=***&project_id=p#video=copy", masked)
}
