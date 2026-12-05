package steel

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
)

// A minimal RFC 6455 client: enough for request/response CDP over one
// connection. The module takes no third-party dependencies, and CDP needs none
// of what a full library adds (compression, subprotocols, streaming writers).

const wsAcceptGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

type wsConn struct {
	conn net.Conn
	br   *bufio.Reader
	// client frames are masked; server frames are not (RFC 6455 §5.1).
	client bool
}

// dialWebSocket opens a client connection. The context's deadline bounds the
// whole conversation, not only the handshake: an inspection that stalls must
// fail closed quickly rather than hold a browser step.
func dialWebSocket(ctx context.Context, rawURL string) (*wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("steel: websocket url: %w", err)
	}
	host, port := u.Hostname(), u.Port()
	var conn net.Conn
	dialer := &net.Dialer{}
	switch u.Scheme {
	case "wss":
		if port == "" {
			port = "443"
		}
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}}
		conn, err = tlsDialer.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	case "ws":
		if port == "" {
			port = "80"
		}
		conn, err = dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	default:
		return nil, fmt.Errorf("steel: websocket scheme %q", u.Scheme)
	}
	if err != nil {
		return nil, fmt.Errorf("steel: websocket dial: %w", err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	ws, err := handshake(conn, u)
	if err != nil {
		stop()
		_ = conn.Close()
		return nil, err
	}
	return ws, nil
}

func handshake(conn net.Conn, u *url.URL) (*wsConn, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(nonce)
	req := "GET " + u.RequestURI() + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Upgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		return nil, fmt.Errorf("steel: websocket handshake: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		return nil, fmt.Errorf("steel: websocket handshake: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, &APIError{StatusCode: resp.StatusCode, Message: "websocket upgrade refused"}
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != acceptKey(key) {
		return nil, errors.New("steel: websocket handshake: bad accept key")
	}
	return &wsConn{conn: conn, br: br, client: true}, nil
}

func acceptKey(key string) string {
	sum := sha1.Sum([]byte(key + wsAcceptGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func (w *wsConn) Close() error {
	_ = w.writeFrame(opClose, []byte{0x03, 0xE8}) // 1000: normal closure
	return w.conn.Close()
}

func (w *wsConn) writeText(p []byte) error { return w.writeFrame(opText, p) }

func (w *wsConn) writeFrame(op byte, payload []byte) error {
	header := []byte{0x80 | op, 0}
	var maskBit byte
	if w.client {
		maskBit = 0x80
	}
	switch n := len(payload); {
	case n < 126:
		header[1] = maskBit | byte(n)
	case n <= 0xFFFF:
		header[1] = maskBit | 126
		header = binary.BigEndian.AppendUint16(header, uint16(n))
	default:
		header[1] = maskBit | 127
		header = binary.BigEndian.AppendUint64(header, uint64(n))
	}
	body := payload
	if w.client {
		mask := make([]byte, 4)
		if _, err := rand.Read(mask); err != nil {
			return err
		}
		header = append(header, mask...)
		body = make([]byte, len(payload))
		for i, b := range payload {
			body[i] = b ^ mask[i%4]
		}
	}
	if _, err := w.conn.Write(append(header, body...)); err != nil {
		return fmt.Errorf("steel: websocket write: %w", err)
	}
	return nil
}

// readMessage returns the next complete data message, answering pings on the
// way. A close frame ends the conversation as io.EOF.
func (w *wsConn) readMessage() ([]byte, error) {
	var message []byte
	for {
		var head [2]byte
		if _, err := io.ReadFull(w.br, head[:]); err != nil {
			return nil, err
		}
		fin, op := head[0]&0x80 != 0, head[0]&0x0F
		masked, n := head[1]&0x80 != 0, uint64(head[1]&0x7F)
		switch n {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(ext[:])
		}
		if n > maxResponseBytes || uint64(len(message))+n > maxResponseBytes {
			return nil, errors.New("steel: websocket message too large")
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(w.br, mask[:]); err != nil {
				return nil, err
			}
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(w.br, payload); err != nil {
			return nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch op {
		case opPing:
			if err := w.writeFrame(opPong, payload); err != nil {
				return nil, err
			}
			continue
		case opPong:
			continue
		case opClose:
			return nil, io.EOF
		case opText, opBinary, opContinuation:
			message = append(message, payload...)
			if fin {
				return message, nil
			}
		default:
			return nil, fmt.Errorf("steel: websocket opcode %d", op)
		}
	}
}
