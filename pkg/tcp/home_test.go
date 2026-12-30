package tcp

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLeadsHome(t *testing.T) {
	addr := func(ip string) net.Addr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: 554} }
	camera := addr("192.0.2.10") // documentation range, no interface has it

	require.True(t, LeadsHome(camera, addr("127.0.0.1")))
	require.True(t, LeadsHome(camera, addr("::1")))
	require.True(t, LeadsHome(camera, addr("::ffff:127.0.0.1")))
	require.True(t, LeadsHome(camera, addr("0.0.0.0")))
	require.False(t, LeadsHome(camera, addr("192.0.2.11")))
	require.False(t, LeadsHome(addr("127.0.0.1"), addr("127.0.0.1")), "a source on this machine stays here")
}

// serve answers on two loopback ports, the first of them plays another device
func serve(t *testing.T, camera, home http.HandlerFunc) (cameraURL string) {
	device, server := httptest.NewServer(camera), httptest.NewServer(home)
	t.Cleanup(device.Close)
	t.Cleanup(server.Close)
	homeURL = server.URL

	was := isHome
	isHome = func(addr net.Addr) bool { return addr.String() == server.Listener.Addr().String() }
	t.Cleanup(func() { isHome = was })
	return device.URL
}

var homeURL string

func TestDoStaysAway(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved" {
			http.Redirect(w, r, "/picture", http.StatusFound)
		} else if r.URL.Path == "/home" {
			http.Redirect(w, r, homeURL+"/api/frame.jpeg?src=hidden", http.StatusFound)
		} else {
			_, _ = io.WriteString(w, "camera")
		}
	}, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "hidden") })

	get := func(url string) (string, error) {
		req, err := http.NewRequest("GET", url, nil)
		require.NoError(t, err)
		res, err := Do(req)
		if err != nil {
			return "", err
		}
		defer Close(res)
		b, err := io.ReadAll(res.Body)
		return string(b), err
	}

	body, err := get(url + "/moved")
	require.NoError(t, err)
	require.Equal(t, "camera", body)

	body, err = get(homeURL)
	require.NoError(t, err, "a source on this machine is the user's own choice")
	require.Equal(t, "hidden", body)

	// the connection to this machine is still open from the request before
	_, err = get(url + "/home")
	require.ErrorIs(t, err, ErrLeadsHome)
}

func TestDoRepeatsWithOneWatch(t *testing.T) {
	url := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "camera") }, http.NotFound)

	req, err := http.NewRequest("GET", url, nil)
	require.NoError(t, err)
	res, err := Do(req)
	require.NoError(t, err)
	Close(res)

	ctx := res.Request.Context()
	require.Equal(t, ctx, StayAway(ctx), "a picture source repeats its request for hours")
}
