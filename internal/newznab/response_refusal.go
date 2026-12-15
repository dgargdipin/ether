package newznab

import (
	"context"
	"errors"
	"io"
	"net/http"
)

// readThrottleError bounds what we read from a throttled response. If the
// document cannot be read, the transport status still establishes a pause.
func readThrottleError(resp *http.Response) error {
	reader, err := decodeBody(resp)
	if err != nil {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(reader, 4096))
	if err != nil {
		return nil
	}
	_, err = parseFeed(body, "")
	return err
}

// responseRefusal classifies a provider document alongside its transport
// status. An independent, explicit account directive takes precedence over
// release wording. A transport throttle alone does not override a release
// refusal, even when the response includes Retry-After.
func (c *Client) responseRefusal(ctx context.Context, resp *http.Response, retry string, parseErr error) error {
	return c.classifyResponseRefusal(ctx, resp, retry, parseErr, rateLimitedHTTP(resp, c.now()))
}

func (c *Client) throttleResponse(ctx context.Context, resp *http.Response, retry string) error {
	return c.classifyResponseRefusal(ctx, resp, retry, readThrottleError(resp), true)
}

func (c *Client) classifyResponseRefusal(ctx context.Context, resp *http.Response, retry string, parseErr error, throttled bool) error {
	now := c.now()
	var doc *APIError
	if errors.As(parseErr, &doc) {
		ae := *doc
		ae.HTTPStatus = resp.StatusCode
		if refusal := ClassifyGrabRefusal(&ae, now); refusal != nil {
			refusal.HTTPStatus, refusal.DocumentCode = ae.HTTPStatus, ae.DocumentCode
			refusal.setRetryAfter(retry, now)
			return refusal
		}
		if ae.Budget || throttled {
			return c.recordRateLimit(ctx, retry, &ae)
		}
		return &ae
	}
	if throttled {
		return c.recordRateLimit(ctx, retry, &APIError{
			Code: resp.StatusCode, HTTPStatus: resp.StatusCode, Description: "too many requests", Budget: true,
		})
	}
	if resp.StatusCode != http.StatusOK {
		ae := apiError(resp.StatusCode, resp.Status).(*APIError)
		ae.HTTPStatus = resp.StatusCode
		return ae
	}
	return parseErr
}
