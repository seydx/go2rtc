package roborock

import (
	"crypto/md5"
	"encoding/json"
	"fmt"
	"io"
	"net/rpc"
	"testing"

	"github.com/stretchr/testify/require"
)

// vacuum answers check_homesec_password like the iot codec and records the
// passwords it was asked for
type vacuum struct {
	password string
	tried    []string

	replies chan reply
	ok      bool
}

type reply struct {
	seq uint64
	ok  bool
}

func (v *vacuum) WriteRequest(r *rpc.Request, body any) error {
	var params struct {
		Password string `json:"password"`
	}
	if err := json.Unmarshal([]byte(body.(string)), &params); err != nil {
		return err
	}
	v.tried = append(v.tried, params.Password)
	v.replies <- reply{seq: r.Seq, ok: params.Password == v.password}
	return nil
}

func (v *vacuum) ReadResponseHeader(r *rpc.Response) error {
	res, ok := <-v.replies
	if !ok {
		return io.EOF
	}
	r.Seq = res.seq
	v.ok = res.ok
	return nil
}

func (v *vacuum) ReadResponseBody(body any) error {
	if body != nil {
		*body.(*bool) = v.ok
	}
	return nil
}

func (v *vacuum) Close() error {
	close(v.replies)
	return nil
}

func md5hex(s string) string {
	return fmt.Sprintf("%x", md5.Sum([]byte(s)))
}

func TestCheckPin(t *testing.T) {
	for _, tc := range []struct {
		name     string
		password string // stored on the vacuum
		pin      string
		tried    []string
		ok       bool
	}{
		{name: "md5 of the pin", password: md5hex("1234"), pin: "1234", tried: []string{md5hex("1234")}, ok: true},
		// #2658: hashed a second time it could never match
		{name: "pre-hashed pin", password: md5hex("1234"), pin: md5hex("1234"), tried: []string{md5hex("1234")}, ok: true},
		// #2689: some app versions store another password
		{name: "pin as is", password: "5678", pin: "5678", tried: []string{md5hex("5678"), "5678"}, ok: true},
		{name: "wrong pin", password: md5hex("1234"), pin: "0000", tried: []string{md5hex("0000"), "0000"}},
		{name: "wrong pre-hashed pin", password: md5hex("1234"), pin: md5hex("0000"), tried: []string{md5hex("0000")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &vacuum{password: tc.password, replies: make(chan reply, 1)}
			c := &Client{iot: rpc.NewClientWithCodec(v)}
			t.Cleanup(func() { _ = c.iot.Close() })

			err := c.checkPin(tc.pin)
			if tc.ok {
				require.NoError(t, err)
				require.Equal(t, tc.password, c.pin)
			} else {
				require.EqualError(t, err, "wrong pin code")
			}
			require.Equal(t, tc.tried, v.tried)
		})
	}
}
