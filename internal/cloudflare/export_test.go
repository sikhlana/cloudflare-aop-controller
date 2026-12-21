package cloudflare

// Queued returns how many calls wait on the rate limit behind the one holding it.
func (c *Client) Queued() int {
	return c.gate.queued()
}
