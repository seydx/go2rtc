package tcp

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/AlexxIT/go2rtc/pkg/xnet"
)

const EndLine = "\r\n"

// Bodies on this path carry control data such as SDP. Interleaved media is read separately.
const maxBodySize = 1 << 20 // 1 MiB

// Response like http.Response, but with any proto
type Response struct {
	Status     string
	StatusCode int
	Proto      string
	Header     textproto.MIMEHeader
	Body       []byte
	Request    *Request
}

func (r *Response) String() string {
	var s strings.Builder
	s.WriteString(r.Proto + " " + r.Status + EndLine)
	writeHeaders(&s, r.Header)
	s.WriteString(EndLine)
	s.Write(r.Body)
	return s.String()
}

func (r *Response) Write(w io.Writer) (err error) {
	_, err = w.Write([]byte(r.String()))
	return
}

func ReadResponse(r *bufio.Reader) (*Response, error) {
	line, header, err := readHeader(r)
	if err != nil {
		return nil, err
	}

	if line == "" {
		return nil, errors.New("empty response on RTSP request")
	}

	ss := strings.SplitN(line, " ", 3)
	if len(ss) != 3 {
		return nil, fmt.Errorf("malformed response: %s", line)
	}

	res := &Response{
		Status: ss[1] + " " + ss[2],
		Proto:  ss[0],
	}

	res.StatusCode, err = strconv.Atoi(ss[1])
	if err != nil {
		return nil, err
	}

	res.Header = header

	res.Body, err = readBody(r, res.Header)
	if err != nil {
		return nil, err
	}

	return res, nil
}

// headerOrder is the RTSP header order used by LIVE555 (VLC). Some servers
// (ex. Google Nest, Wowza) are sensitive to the order and ignore a request
// unless CSeq is the first header.
// https://github.com/AlexxIT/go2rtc/issues/2622
var headerOrder = []string{
	"CSeq",
	"Authorization",
	"User-Agent",
	"Accept",
	"Content-Type",
	"Range",
	"Transport",
	"Require",
	"Session",
	"Server",
	"Public",
	"Www-Authenticate",
	"Content-Length",
}

// writeHeaders writes the first value of each header in headerOrder, the key
// in any case (Header.Set stores CSeq as Cseq). Headers outside the list
// follow sorted, none is dropped.
func writeHeaders(s *strings.Builder, header textproto.MIMEHeader) {
	keys := make([]string, 0, len(header))
	for k, v := range header {
		if len(v) != 0 {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b string) int {
		if i, j := headerRank(a), headerRank(b); i != j {
			return i - j
		}
		return strings.Compare(a, b)
	})
	for _, k := range keys {
		s.WriteString(k + ": " + header[k][0] + EndLine)
	}
}

func headerRank(key string) int {
	for i, name := range headerOrder {
		if strings.EqualFold(key, name) {
			return i
		}
	}
	return len(headerOrder)
}

// Request like http.Request, but with any proto
type Request struct {
	Method string
	URL    *url.URL
	Proto  string
	Header textproto.MIMEHeader
	Body   []byte
}

func (r *Request) String() string {
	var s strings.Builder
	s.WriteString(r.Method + " " + r.URL.String() + " " + r.Proto + EndLine)
	writeHeaders(&s, r.Header)
	s.WriteString(EndLine)
	s.Write(r.Body)
	return s.String()
}

func (r *Request) Write(w io.Writer) (err error) {
	_, err = w.Write([]byte(r.String()))
	return
}

func ReadRequest(r *bufio.Reader) (*Request, error) {
	line, header, err := readHeader(r)
	if err != nil {
		return nil, err
	}

	ss := strings.SplitN(line, " ", 3)
	if len(ss) != 3 {
		return nil, fmt.Errorf("wrong request: %s", line)
	}

	req := &Request{
		Method: ss[0],
		Proto:  ss[2],
	}

	req.URL, err = url.Parse(ss[1])
	if err != nil {
		return nil, err
	}

	req.Header = header

	req.Body, err = readBody(r, req.Header)
	if err != nil {
		return nil, err
	}

	return req, nil
}

func readHeader(r *bufio.Reader) (string, textproto.MIMEHeader, error) {
	tp := textproto.NewReader(r)

	line, err := tp.ReadLine()
	if err != nil {
		return "", nil, err
	}

	header, err := tp.ReadMIMEHeader()
	if err != nil {
		return "", nil, err
	}

	return line, header, nil
}

func readBody(r io.Reader, header textproto.MIMEHeader) ([]byte, error) {
	size, err := xnet.ContentLength(header, maxBodySize)
	if err != nil {
		return nil, err
	}
	if size <= 0 {
		return nil, nil
	}

	body := make([]byte, int(size))
	if _, err = io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return body, nil
}
