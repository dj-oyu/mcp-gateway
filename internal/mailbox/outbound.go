package mailbox

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/store"
)

const requestTimeout = 10 * time.Second

// Why a call to an agent failed. The specification of MCP Events fixes these words, so that nobody
// can use the gateway to look at an address.
const (
	failRefused   = "connection_refused"
	failTimeout   = "timeout"
	failTLS       = "tls_error"
	fail4xx       = "http_4xx"
	fail5xx       = "http_5xx"
	failChallenge = "challenge_failed"
)

// outbound is the only way from the mailbox to an address outside.
type outbound struct{ client *http.Client }

func newOutbound() outbound {
	dialer := &net.Dialer{
		Timeout: requestTimeout,
		// This runs for the very address that is about to be connected, after the name was looked up.
		// A name that points into the home network or the tailnet ends here.
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !isPublic(ap.Addr()) {
				return errNotPublic
			}
			return nil
		},
	}
	return outbound{&http.Client{
		Timeout: requestTimeout,
		// No proxy: it would connect in our place, past the check above.
		Transport: &http.Transport{
			DialContext: dialer.DialContext, ForceAttemptHTTP2: true,
			TLSHandshakeTimeout: requestTimeout, MaxIdleConns: 4, IdleConnTimeout: time.Minute,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

var errNotPublic = errors.New("not a public address")

// notPublic are the special-purpose blocks of IANA that net/netip does not know.
var notPublic = func() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20",
	} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

func isPublic(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() || a.Zone() != "" {
		return false
	}
	if a.Is6() && !netip.MustParsePrefix("2000::/3").Contains(a) {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// post sends one request and gives the start of the answer. category is empty after a 2xx.
func (o outbound) post(ctx context.Context, url string, header http.Header, body []byte) (answer []byte, status int, category string) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, 0, failRefused
	}
	req.Header = header
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "mcp-gateway-mailbox")
	resp, err := o.client.Do(req)
	if err != nil {
		return nil, 0, categoryOf(err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, _ = io.ReadAll(io.LimitReader(resp.Body, 8*1024))
	switch {
	case resp.StatusCode/100 == 2:
		return answer, resp.StatusCode, ""
	case resp.StatusCode >= 500:
		return nil, resp.StatusCode, fail5xx
	default:
		return nil, resp.StatusCode, fail4xx
	}
}

// categoryOf never passes on the text of an error: it holds the whole address.
func categoryOf(err error) string {
	var timeout interface{ Timeout() bool }
	var cert *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var alert tls.AlertError
	var unknown x509.UnknownAuthorityError
	switch {
	case errors.As(err, &timeout) && timeout.Timeout():
		return failTimeout
	case errors.As(err, &cert), errors.As(err, &record), errors.As(err, &alert), errors.As(err, &unknown):
		return failTLS
	}
	return failRefused
}

// webhook sends a signed body to a subscription, as Standard Webhooks describes it.
func (o outbound) webhook(ctx context.Context, b store.MailboxSubscription, messageID string, body []byte, now time.Time) (answer []byte, status int, category string) {
	ts := strconv.FormatInt(now.Unix(), 10)
	signatures := []string{sign(b.Secret, messageID, ts, body)}
	if b.OldSecret != "" && now.Before(b.OldUntil) {
		signatures = append(signatures, sign(b.OldSecret, messageID, ts, body))
	}
	h := http.Header{}
	h.Set("webhook-id", messageID)
	h.Set("webhook-timestamp", ts)
	h.Set("webhook-signature", strings.Join(signatures, " "))
	h.Set("X-MCP-Subscription-Id", b.ID)
	return o.post(ctx, b.URL, h, body)
}

func sign(secret, messageID, timestamp string, body []byte) string {
	key, _ := decodeSecret(secret)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(messageID + "." + timestamp + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// verify asks the address to repeat a random word, which only a receiver of these events does.
func (o outbound) verify(ctx context.Context, b store.MailboxSubscription, now time.Time) (category string) {
	challenge := rand.Text()
	body, _ := json.Marshal(map[string]string{"type": "verification", "challenge": challenge})
	answer, _, category := o.webhook(ctx, b, "msg_verification_"+rand.Text(), body, now)
	if category != "" {
		return category
	}
	var got struct {
		Challenge string `json:"challenge"`
	}
	if json.Unmarshal(answer, &got) != nil || subtle.ConstantTimeCompare([]byte(got.Challenge), []byte(challenge)) != 1 {
		return failChallenge
	}
	return ""
}

// start calls the start URL of a service that knows no MCP Events.
func (o outbound) start(ctx context.Context, p Peer, ev store.MailboxEvent) (category string) {
	body, _ := json.Marshal(map[string]string{"type": ev.Name, "letter_id": ev.LetterID})
	_, _, category = o.post(ctx, p.WakeURL, http.Header{"Authorization": {"Bearer " + p.WakeKey}}, body)
	return category
}
