package dialect

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/outcome"
	"github.com/ZevZev-AI/zevroute/internal/sigv4"
	"github.com/ZevZev-AI/zevroute/internal/spool"
)

// awsKey reads a sigv4 credential: JSON {"access_key_id",
// "secret_access_key", "session_token"} or ACCESS_KEY:SECRET[:TOKEN].
func awsKey(key string) (ak, sk, token string, err error) {
	bad := errors.New(`credential must be {"access_key_id", "secret_access_key"[, "session_token"]} or ACCESS_KEY:SECRET[:SESSION_TOKEN]`)
	if strings.HasPrefix(strings.TrimSpace(key), "{") {
		var v struct {
			AK    string `json:"access_key_id"`
			SK    string `json:"secret_access_key"`
			Token string `json:"session_token"`
		}
		if json.Unmarshal([]byte(key), &v) != nil || v.AK == "" || v.SK == "" {
			return "", "", "", bad
		}
		return v.AK, v.SK, v.Token, nil
	}
	parts := strings.SplitN(key, ":", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", bad
	}
	if len(parts) == 3 {
		token = parts[2]
	}
	return parts[0], parts[1], token, nil
}

// payloadHash is the hex SHA-256 of the body as sent: spooled media is
// hashed by streaming its encoding, never held in memory.
func (c *Client) payloadHash(body []byte) (string, error) {
	if len(body) == 0 {
		return sigv4.EmptyPayload, nil
	}
	if !spool.Has(body) || c.Spool == nil {
		sum := sha256.Sum256(body)
		return hex.EncodeToString(sum[:]), nil
	}
	r, _, err := c.Spool.Expand(body)
	if err != nil {
		return "", err
	}
	defer r.Close()
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// signRequest signs req with SigV4 when the dialect asks for it. body is
// the unexpanded request body.
func (c *Client) signRequest(req *http.Request, tr *tokenRequest, body []byte) error {
	if tr == nil || tr.auth.Type != config.AuthSigV4 {
		return nil
	}
	ak, sk, token, err := awsKey(tr.key)
	if err != nil {
		return &TokenError{Class: outcome.UpstreamAuth, Detail: err.Error()}
	}
	sum, err := c.payloadHash(body)
	if err != nil {
		return fmt.Errorf("hash body: %w", err)
	}
	sigv4.Signer{AccessKey: ak, SecretKey: sk, SessionToken: token, Region: tr.region, Service: tr.service}.Sign(req, sum, time.Now())
	return nil
}
