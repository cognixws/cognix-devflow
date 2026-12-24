package hostapi

// Settings are the values the person chose for this extension, each field's
// default filled in. A save starts the process again, so one read is enough.
func (c *Client) Settings() (map[string]any, error) {
	var out struct {
		Values map[string]any `json:"values"`
	}
	return out.Values, c.get("/api/ext/v1/settings", &out)
}
