package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrTooLarge: the relay refused a push for its size; send a smaller page.
var ErrTooLarge = errors.New("relay: segment too large")

// ErrAuth: the relay does not know this store or laptop, or the token is
// wrong (stores.json not updated yet, or a wrong key).
var ErrAuth = errors.New("relay: not authorized (store not in the relay config, or wrong key)")

// ErrBusy: rate limited.
var ErrBusy = errors.New("relay: too many requests")

// Client talks to the relay for one laptop. It only ever sends ciphertext.
type Client struct {
	Base  string // e.g. https://mesh.silongstrategies.com/rtsync
	Keys  *Keys
	Node  string
	Epoch string // Keys.Epoch of the seed tag; "" for none
	HTTP  *http.Client
	token string
}

// NewClient builds a client for laptop node of the store whose shared key is key.
func NewClient(base, key, node string) (*Client, error) {
	k, err := Derive(key)
	if err != nil {
		return nil, err
	}
	return &Client{Base: strings.TrimRight(base, "/"), Keys: k, Node: node,
		HTTP: &http.Client{Timeout: 15 * time.Second}, token: k.Token(node)}, nil
}

func (c *Client) do(ctx context.Context, method, path string, body []byte, out any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("X-RT-Store", c.Keys.StoreID)
	req.Header.Set("X-RT-Node", c.Node)
	if c.Epoch != "" {
		req.Header.Set("X-RT-Epoch", c.Epoch)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 128<<20))
	if err != nil {
		return err
	}
	switch {
	case resp.StatusCode == http.StatusRequestEntityTooLarge:
		return ErrTooLarge
	case resp.StatusCode == http.StatusUnauthorized:
		return ErrAuth
	case resp.StatusCode == http.StatusTooManyRequests:
		return ErrBusy
	case resp.StatusCode == http.StatusNoContent:
		return nil
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("relay %s %s: %s %s", method, strings.SplitN(path, "?", 2)[0], resp.Status, strings.TrimSpace(string(raw)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// Outbox reports what the relay holds of this laptop's changes.
func (c *Client) Outbox(ctx context.Context) (BoxState, error) {
	var st BoxState
	return st, c.do(ctx, "GET", "/v1/outbox", nil, &st)
}

// Push stores one sealed segment covering seq from..to.
func (c *Client) Push(ctx context.Context, from, to int64, sealed []byte) (BoxState, error) {
	var st BoxState
	q := "/v1/seg?from=" + strconv.FormatInt(from, 10) + "&to=" + strconv.FormatInt(to, 10)
	return st, c.do(ctx, "PUT", q, sealed, &st)
}

// Inbox fetches the peer's segments past after (and acknowledges up to after).
func (c *Client) Inbox(ctx context.Context, after int64) (Inbox, error) {
	var in Inbox
	return in, c.do(ctx, "GET", "/v1/inbox?after="+strconv.FormatInt(after, 10), nil, &in)
}

// PutStatus replaces this laptop's sealed status.
func (c *Client) PutStatus(ctx context.Context, sealed []byte) error {
	return c.do(ctx, "PUT", "/v1/status", sealed, nil)
}

// Reset deletes both laptops' mailboxes in this client's epoch.
func (c *Client) Reset(ctx context.Context) error {
	return c.do(ctx, "DELETE", "/v1/epoch", nil, nil)
}

// Wait blocks until the peer has pushed past after, or the timeout passes.
func (c *Client) Wait(ctx context.Context, after int64, timeout time.Duration) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout+15*time.Second)
	defer cancel()
	var out struct {
		Ready bool `json:"ready"`
	}
	hc := *c.HTTP
	hc.Timeout = 0 // the context bounds it
	cc := *c
	cc.HTTP = &hc
	q := "/v1/wait?after=" + strconv.FormatInt(after, 10) + "&timeout=" + strconv.Itoa(int(timeout/time.Second))
	err := cc.do(ctx, "GET", q, nil, &out)
	return out.Ready, err
}
