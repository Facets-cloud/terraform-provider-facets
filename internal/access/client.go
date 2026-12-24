package access

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	rolePath       = "/cc-ui/v1/custom-role"
	groupPath      = "/cc-ui/v1/user-groups/"
	permissionPath = "/cc-ui/v1/dropdown/getAllPermissions"
)

type document map[string]any

type client struct {
	base, user, token string
	http              *http.Client
	usersOnce         sync.Once
	users             []document
	usersErr          error
}

type apiError struct {
	method string
	status int
}

func (e *apiError) Error() string {
	message := e.method + " Facets API request failed"
	if e.status != 0 {
		message += fmt.Sprintf(" (HTTP %d)", e.status)
	}
	return message
}

func missing(err error) bool {
	var failure *apiError
	return errors.As(err, &failure) && failure.status == http.StatusNotFound
}

func transient(err error) bool {
	var failure *apiError
	return errors.As(err, &failure) && (failure.status == 0 || failure.status == 429 || failure.status >= 500)
}

func validSegment(value string) bool {
	return strings.TrimSpace(value) != "" && value != "." && value != ".." && !strings.ContainsAny(value, `/\%?#;`)
}

func (c *client) request(ctx context.Context, method, route string, body any, out any) error {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return errors.New("could not encode Facets API request")
		}
	}
	for attempt := 0; ; attempt++ {
		err := c.requestOnce(ctx, method, route, payload, out)
		if route == userPath || method != http.MethodGet || !transient(err) || attempt == 2 {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(1<<attempt) * 100 * time.Millisecond):
		}
	}
}

func (c *client) requestOnce(ctx context.Context, method, route string, payload []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.base+route, bytes.NewReader(payload))
	if err != nil {
		return errors.New("invalid Facets API request")
	}
	req.SetBasicAuth(c.user, c.token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return &apiError{method: method}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &apiError{method: method, status: resp.StatusCode}
	}
	if out == nil {
		return nil
	}
	const limit = 16 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		return errors.New("could not read Facets API response")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(out); err != nil {
		return errors.New("invalid Facets API response")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("invalid Facets API response")
	}
	return nil
}

func objectRoute(base, id string) (string, error) {
	if !validSegment(id) {
		return "", errors.New("invalid Facets object identity")
	}
	return base + url.PathEscape(id), nil
}

func (c *client) get(ctx context.Context, base, id string) (document, error) {
	route, err := objectRoute(base, id)
	if err != nil {
		return nil, err
	}
	var object document
	if err := c.request(ctx, http.MethodGet, route, nil, &object); err != nil {
		return nil, err
	}
	if object == nil {
		return nil, errors.New("missing Facets object in API response")
	}
	return object, nil
}
