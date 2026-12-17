package hostapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// Caller is what the daemon admitted, independent of executor stdin.
type Caller struct {
	RequestID, Agent, Workspace, WorkDir, Capability, Tool string
	Arguments                                              json.RawMessage
}

// VerifyCaller consumes the proof while the executor invocation is live.
// Never follow a redirect, retry redemption, or expose either credential.
func (c *Client) VerifyCaller(ctx context.Context, proof string) (Caller, error) {
	var caller Caller
	body, _ := json.Marshal(map[string]string{"callerProof": proof})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/api/ext/v1/tool-caller/verify", bytes.NewReader(body))
	if err != nil {
		return caller, err
	}
	req.Header.Set("X-PiCode-Extension-Token", c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return caller, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&caller) != nil {
		return Caller{}, errors.New("invalid or expired tool caller proof")
	}
	return caller, nil
}
