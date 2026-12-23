// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package resp is the minimal client side of RESP, the protocol of Valkey and Redis: a command
// encoded as an array of bulk strings, a reply read with its size bounded. No dependency. Used by
// the product monitor of the Valkey/Redis apps (cluster/monitor_app_redis.go) and by the Valkey
// destination of the CDC core (plugins/replication/cdc/valkey.go).
package resp

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// ServerError is an error reply ("-ERR ...", "-WRONGPASS ...").
type ServerError string

func (e ServerError) Error() string { return string(e) }

// Command encodes a command as a RESP array of bulk strings.
func Command(args ...string) []byte {
	return AppendCommand(nil, args...)
}

// AppendCommand appends the encoding of a command to b (a pipeline of commands).
func AppendCommand(b []byte, args ...string) []byte {
	b = append(b, '*')
	b = strconv.AppendInt(b, int64(len(args)), 10)
	b = append(b, '\r', '\n')
	for _, a := range args {
		b = append(b, '$')
		b = strconv.AppendInt(b, int64(len(a)), 10)
		b = append(b, '\r', '\n')
		b = append(b, a...)
		b = append(b, '\r', '\n')
	}
	return b
}

// maxArray bounds the elements of one array reply (SCAN, SSCAN, MGET answer arrays).
const maxArray = 1 << 20

// ReadReply reads one reply: a simple string or a bulk string as string, an integer as int64, a
// nil bulk or array as nil, an array as []interface{}, an error reply as a ServerError error. A
// bulk string longer than maxBulk bytes is refused (its connection is then unusable).
func ReadReply(r *bufio.Reader, maxBulk int) (interface{}, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return nil, errors.New("empty reply")
	}
	switch line[0] {
	case '+':
		return line[1:], nil
	case ':':
		n, err := strconv.ParseInt(line[1:], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("bad integer reply %q", line)
		}
		return n, nil
	case '-':
		return nil, ServerError(line[1:])
	case '$':
		n, err := strconv.Atoi(line[1:])
		if err != nil {
			return nil, fmt.Errorf("bad bulk length %q", line)
		}
		if n < 0 {
			return nil, nil
		}
		if n > maxBulk {
			return nil, fmt.Errorf("reply of %d bytes over the %d limit", n, maxBulk)
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		return string(buf[:n]), nil
	case '*':
		n, err := strconv.Atoi(line[1:])
		if err != nil {
			return nil, fmt.Errorf("bad array length %q", line)
		}
		if n < 0 {
			return nil, nil
		}
		if n > maxArray {
			return nil, fmt.Errorf("array of %d elements over the %d limit", n, maxArray)
		}
		out := make([]interface{}, n)
		for i := range out {
			// an error element is kept as the element, the array read whole
			v, err := ReadReply(r, maxBulk)
			var se ServerError
			if err != nil && !errors.As(err, &se) {
				return nil, err
			}
			if err != nil {
				v = se
			}
			out[i] = v
		}
		return out, nil
	}
	return nil, fmt.Errorf("unexpected reply %q", line)
}

// IsAuthError: the server refused the password, or asked for one.
func IsAuthError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "NOAUTH") || strings.Contains(s, "WRONGPASS") || strings.Contains(s, "invalid password") || strings.Contains(s, "invalid username-password")
}
