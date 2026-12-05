package webhookdelivery

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/eventview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

const maxConcurrent = 8

type Dispatcher struct {
	gate   *workgate.Gate
	store  *storage.Store
	cipher *secrets.Cipher
	clock  shadway.Clock
	log    *slog.Logger
	client *http.Client
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

func New(store *storage.Store, cipher *secrets.Cipher, clock shadway.Clock, logger *slog.Logger) *Dispatcher {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = safeDial
	return &Dispatcher{
		store: store, cipher: cipher, clock: clock, log: logger, done: make(chan struct{}),
		client: &http.Client{Transport: transport, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func (d *Dispatcher) Start() {
	d.once.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		d.cancel = cancel
		go d.loop(ctx)
	})
}

func (d *Dispatcher) Stop() {
	if d.cancel == nil {
		return
	}
	d.cancel()
	<-d.done
}

func (d *Dispatcher) loop(ctx context.Context) {
	defer close(d.done)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for len(sem) < cap(sem) && d.gate.Open() {
				now := d.clock.Now().UTC()
				token := ids.New("whl")
				delivery, err := d.store.ClaimWebhookDelivery(ctx, token, now, now.Add(time.Minute))
				if errors.Is(err, storage.ErrNotFound) {
					break
				}
				if err != nil {
					d.log.Warn("webhook delivery: claim", "err", err)
					break
				}
				sem <- struct{}{}
				wg.Add(1)
				go func() {
					defer func() { <-sem; wg.Done() }()
					d.deliver(ctx, delivery, token)
				}()
			}
		}
	}
}

func (d *Dispatcher) deliver(ctx context.Context, delivery storage.WebhookDelivery, token string) {
	view, err := eventview.Project(delivery.Event, delivery.Event.Mode)
	if err != nil {
		d.fail(ctx, delivery, token, nil, err)
		return
	}
	body, err := json.Marshal(view)
	if err != nil {
		d.fail(ctx, delivery, token, nil, err)
		return
	}
	sealed, err := d.cipher.Open(delivery.SecretCiphertext)
	if err != nil {
		d.fail(ctx, delivery, token, nil, fmt.Errorf("open endpoint secret: %w", err))
		return
	}
	secret, err := decodeSecret(string(sealed))
	zeroBytes(sealed)
	if err != nil {
		d.fail(ctx, delivery, token, nil, err)
		return
	}
	defer zeroBytes(secret)
	signedAt := d.clock.Now().UTC()
	timestamp := signedAt.Unix()
	keys := [][]byte{secret}
	if delivery.PrevSecretExpiresAt != nil && signedAt.Before(*delivery.PrevSecretExpiresAt) && len(delivery.PrevSecretCiphertext) > 0 {
		previousSealed, err := d.cipher.Open(delivery.PrevSecretCiphertext)
		if err != nil {
			d.fail(ctx, delivery, token, nil, fmt.Errorf("open previous endpoint secret: %w", err))
			return
		}
		previous, err := decodeSecret(string(previousSealed))
		zeroBytes(previousSealed)
		if err != nil {
			d.fail(ctx, delivery, token, nil, err)
			return
		}
		defer zeroBytes(previous)
		keys = append(keys, previous)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, delivery.URL, strings.NewReader(string(body)))
	if err != nil || req.URL.Scheme != "https" {
		d.fail(ctx, delivery, token, nil, errors.New("endpoint URL must be HTTPS"))
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Shadway-Webhooks/1.0")
	req.Header.Set("Shadway-Webhook-Id", delivery.ID)
	req.Header.Set("Shadway-Signature", signature(keys, delivery.ID, timestamp, body))
	resp, err := d.client.Do(req)
	if err != nil {
		d.fail(ctx, delivery, token, nil, err)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := d.store.CompleteWebhookDelivery(ctx, delivery.ID, delivery.EndpointID, token, resp.StatusCode, d.clock.Now().UTC()); err != nil && !errors.Is(err, storage.ErrNotFound) {
			d.log.Warn("webhook delivery: complete", "delivery", delivery.ID, "err", err)
		}
		return
	}
	d.fail(ctx, delivery, token, &resp.StatusCode, fmt.Errorf("endpoint returned HTTP %d", resp.StatusCode))
}

func (d *Dispatcher) fail(ctx context.Context, delivery storage.WebhookDelivery, token string, status *int, cause error) {
	delay := time.Second << min(delivery.AttemptCount-1, 12)
	if delay > time.Hour {
		delay = time.Hour
	}
	detail := cause.Error()
	if len(detail) > 500 {
		detail = detail[:500]
	}
	now := d.clock.Now().UTC()
	if err := d.store.FailWebhookDelivery(ctx, delivery.ID, delivery.EndpointID, token, status, detail, now.Add(delay), now); err != nil && !errors.Is(err, storage.ErrNotFound) {
		d.log.Warn("webhook delivery: release", "delivery", delivery.ID, "err", err)
	}
}

func decodeSecret(token string) ([]byte, error) {
	raw, ok := strings.CutPrefix(token, "whsec_")
	if !ok {
		return nil, errors.New("webhook secret has invalid prefix")
	}
	secret, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(secret) < 32 {
		return nil, errors.New("webhook secret is invalid")
	}
	return secret, nil
}

func signature(secrets [][]byte, id string, timestamp int64, body []byte) string {
	parts := []string{fmt.Sprintf("t=%d", timestamp)}
	for _, secret := range secrets {
		h := hmac.New(sha256.New, secret)
		_, _ = fmt.Fprintf(h, "%s.%d.", id, timestamp)
		h.Write(body)
		parts = append(parts, "v1="+hex.EncodeToString(h.Sum(nil)))
	}
	return strings.Join(parts, ",")
}

func zeroBytes(value []byte) {
	for i := range value {
		value[i] = 0
	}
}

func safeDial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	resolveCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(resolveCtx, "ip", host)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	for _, addr := range addrs {
		if webhookPublicIP(addr.Unmap()) {
			return dialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
		}
	}
	return nil, errors.New("webhook destination resolves to a non-public address")
}

func webhookPublicIP(addr netip.Addr) bool {
	if !addr.IsValid() || !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() {
		return false
	}
	for _, prefix := range []string{"100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "100::/64", "2001:db8::/32"} {
		if netip.MustParsePrefix(prefix).Contains(addr) {
			return false
		}
	}
	return true
}

// UseGate stops the dispatcher claiming new work once a newer version is active: it
// finishes what it holds. Nil is always open.
func (d *Dispatcher) UseGate(g *workgate.Gate) { d.gate = g }
