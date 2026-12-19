package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/logoscore/logos-golang-protocol/protocol"
)

// A reverse-persistent connection (docs: contracts/channel-core-connections/):
// the minion keeps a WebSocket open to the HTTP channel. Its messages go as
// binary frames packed like a request body; core's come back packed like a
// response: the reply to each of the minion's (always one, empty when core
// has nothing to say), and the messages core starts, tasks pushed within the
// minion's get_tasks allowance and cancels. The session goes on over it as
// it would through requests; when it drops, the next exchange opens another.
// While it is open the minion does not check in on a schedule: core pushes
// what it has, the channel closes the socket when its own to core closes
// (so the minion connects again and its first message links the new one),
// and the minion pings every wsPing to find a link that died silently.

// wsLink is the minion's WebSocket to the channel.
type wsLink struct {
	conn connection

	mu sync.Mutex
	ws *websocket.Conn
	// closing is the WebSocket the minion closes itself (a switch, a
	// session's end): its close is no news for the operators.
	closing *websocket.Conn
	// keys open what comes under each id: the build's, the stage's, the
	// session's.
	keys map[[16]byte]protocol.AES256CBCHMACSHA256Material
	// waiting are the minion's messages waiting for their replies, by id.
	waiting map[string]chan reply
	// gen counts the WebSockets opened: the one open now's (state).
	gen uint64
	// pushes are the messages core starts, until the loop takes them.
	pushes *pushQueue
	// lost says the WebSocket closed: the session connects again, backing
	// off.
	lost chan struct{}
}

func newWSLink(conn connection) *wsLink {
	return &wsLink{conn: conn, keys: map[[16]byte]protocol.AES256CBCHMACSHA256Material{},
		waiting: map[string]chan reply{}, pushes: newPushQueue(), lost: make(chan struct{}, 1)}
}

// wsURL is the connection's URL as a WebSocket's.
func (c connection) wsURL() string {
	u := c.url()
	switch {
	case strings.HasPrefix(u, "https://"):
		return "wss://" + strings.TrimPrefix(u, "https://")
	case strings.HasPrefix(u, "http://"):
		return "ws://" + strings.TrimPrefix(u, "http://")
	}
	return u
}

// open dials the channel when no WebSocket is open.
func (l *wsLink) open() (*websocket.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ws != nil {
		return l.ws, nil
	}
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: !l.conn.verify(), ServerName: l.conn.param(httpSNI)}, //nolint:gosec // the endpoint's own setting
	}}
	h := http.Header{}
	if ua := l.conn.param(httpUserAgent); ua != "" {
		h.Set("User-Agent", ua)
	}
	for k, v := range l.conn.headers() {
		h.Set(k, v)
	}
	opts := &websocket.DialOptions{HTTPClient: client, HTTPHeader: h, CompressionMode: websocket.CompressionDisabled}
	if host := l.conn.param(httpHostHeader); host != "" {
		opts.Host = host
	}
	ctx, cancel := context.WithTimeout(context.Background(), l.conn.timeout())
	defer cancel()
	ws, resp, err := websocket.Dial(ctx, l.conn.wsURL(), opts)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("open the WebSocket: %w", err)
	}
	ws.SetReadLimit(protocol.MaxMinionMessageSize + 1024)
	l.ws = ws
	l.gen++
	log.Printf("WebSocket open to %s", l.conn.wsURL())
	go l.read(ws, l.gen)
	go l.ping(ws)
	return ws, nil
}

// wsPing is how often the minion pings the channel over its WebSocket.
var wsPing = 30 * time.Second

// ping pings the channel every wsPing until ws closes; one not answered
// within the connection's request timeout closes ws, which the session
// sees as lost.
func (l *wsLink) ping(ws *websocket.Conn) {
	t := time.NewTicker(wsPing)
	defer t.Stop()
	for range t.C {
		l.mu.Lock()
		current := l.ws == ws
		l.mu.Unlock()
		if !current {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), l.conn.timeout())
		err := ws.Ping(ctx)
		cancel()
		if err != nil {
			log.Printf("WebSocket ping not answered: %v", err)
			_ = ws.CloseNow()
			return
		}
	}
}

// read takes what comes over ws, the gen-th, until it closes: replies to
// their waiters, what core starts to pushes (never waiting on the loop).
func (l *wsLink) read(ws *websocket.Conn, gen uint64) {
	defer l.drop(ws)
	for {
		typ, data, err := ws.Read(context.Background())
		if err != nil {
			log.Printf("WebSocket closed: %v", err)
			l.mu.Lock()
			ours := l.closing == ws
			l.mu.Unlock()
			if !ours {
				report(protocol.FeedbackWarning, feedbackConnectionError, nil, "the WebSocket to the channel closed: %v; it opens again", err)
			}
			return
		}
		if typ != websocket.MessageBinary {
			continue
		}
		id, sealed, err := unpack(data)
		if err != nil || len(sealed) == 0 {
			continue
		}
		l.mu.Lock()
		keys, ok := l.keys[id]
		l.mu.Unlock()
		if !ok {
			log.Printf("a frame under %s, which this minion has no keys for", formatUUID(id[:]))
			continue
		}
		plain, err := protocol.OpenFrame(keys, id, protocol.FrameCoreToMinion, sealed)
		if err != nil {
			log.Printf("a frame that does not open: %v", err)
			continue
		}
		msg, err := readCore(plain)
		if err != nil {
			log.Printf("a message from core that does not read")
			continue
		}
		if msg.Re != nil {
			l.mu.Lock()
			ch := l.waiting[string(msg.Re)]
			delete(l.waiting, string(msg.Re))
			l.mu.Unlock()
			if ch != nil {
				ch <- reply{msg: msg, pushed: l.pushes.count(), gen: gen}
			}
			continue
		}
		log.Printf("core sent a message: %d item(s)", len(msg.Items))
		l.pushes.put(msg)
	}
}

// drop forgets ws and closes it: it closed, or failed an exchange (a
// write, a reply not in time), so the next exchange opens another. When it
// was the one in use, what waits for a reply over it fails and the session
// hears it lost; one dropped already changes nothing.
func (l *wsLink) drop(ws *websocket.Conn) {
	l.mu.Lock()
	if l.ws == ws {
		l.ws = nil
		select {
		case l.lost <- struct{}{}:
		default:
		}
		for id, ch := range l.waiting {
			close(ch)
			delete(l.waiting, id)
		}
	}
	l.mu.Unlock()
	_ = ws.CloseNow()
}

// exchange sends one message with items under id, sealed with keys, and
// returns core's reply to it, as exchange does through a request.
func (l *wsLink) exchange(id [16]byte, keys protocol.AES256CBCHMACSHA256Material, items ...any) (protocol.CoreMessage, error) {
	r, err := l.exchangeOn(false, 0, id, keys, items...)
	return r.msg, err
}

// exchangeOn is exchange, with what came with the reply; a side message
// goes only over the gen-th WebSocket, open now, and opens none.
func (l *wsLink) exchangeOn(side bool, gen uint64, id [16]byte, keys protocol.AES256CBCHMACSHA256Material, items ...any) (reply, error) {
	var answer reply
	msgID, frame, plainLen, err := seal(id, keys, items)
	if err != nil {
		return answer, err
	}
	body, err := pack(id, frame)
	if err != nil {
		return answer, err
	}
	var ws *websocket.Conn
	if side {
		l.mu.Lock()
		if l.gen == gen {
			ws = l.ws
		}
		l.mu.Unlock()
		if ws == nil {
			return answer, errSocketGone
		}
	} else if ws, err = l.open(); err != nil {
		return answer, err
	}
	replyCh := make(chan reply, 1)
	l.mu.Lock()
	l.keys[id] = keys
	l.waiting[string(msgID)] = replyCh
	l.mu.Unlock()
	log.Printf("message %x under %s over the WebSocket: %d bytes of CBOR, %d packed", msgID, formatUUID(id[:]), plainLen, len(body))
	ctx, cancel := context.WithTimeout(context.Background(), l.conn.timeout())
	defer cancel()
	sent := time.Now()
	if err := ws.Write(ctx, websocket.MessageBinary, body); err != nil {
		l.forget(msgID)
		l.drop(ws)
		return answer, fmt.Errorf("write: %w", err)
	}
	select {
	case r, ok := <-replyCh:
		if !ok {
			return answer, errors.New("the WebSocket closed before the reply")
		}
		if !bytes.Equal(r.msg.Re, msgID) {
			return answer, fmt.Errorf("the reply answers %x, not our message", r.msg.Re)
		}
		lastRoundtrip.note(time.Since(sent))
		log.Printf("core's reply over the WebSocket: %d item(s)", len(r.msg.Items))
		return r, nil
	case <-ctx.Done():
		// A WebSocket that does not answer in time is taken for dead.
		l.forget(msgID)
		l.drop(ws)
		return answer, errors.New("no reply over the WebSocket in time: it is closed, the next exchange opens another")
	}
}

func (l *wsLink) forget(msgID []byte) {
	l.mu.Lock()
	delete(l.waiting, string(msgID))
	l.mu.Unlock()
}

func (l *wsLink) pushed() *pushQueue    { return l.pushes }
func (l *wsLink) lostCh() chan struct{} { return l.lost }

// state is the WebSocket open now: its gen, and whether one is.
func (l *wsLink) state() (uint64, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.gen, l.ws != nil
}

// close closes the WebSocket, if one is open.
func (l *wsLink) close() {
	l.mu.Lock()
	ws := l.ws
	l.closing = ws
	l.mu.Unlock()
	if ws != nil {
		_ = ws.Close(websocket.StatusNormalClosure, "")
	}
}
