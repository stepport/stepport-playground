package payments

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

// Build a fresh request for each dependency. Only the correlation ID is propagated.
func call(ctx context.Context, method, target, trace string, timeout time.Duration, input, result any) (int, error) {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set(correlation, trace)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if result == nil {
		return res.StatusCode, nil
	}
	if res.StatusCode != http.StatusOK {
		return res.StatusCode, errors.New("unexpected dependency status")
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return res.StatusCode, err
	}
	if len(data) > maxBody {
		return res.StatusCode, errors.New("dependency response too large")
	}
	return res.StatusCode, json.Unmarshal(data, result)
}

func dependencyError(name string, err error) creation {
	if errors.Is(err, context.DeadlineExceeded) {
		return creation{status: http.StatusGatewayTimeout, code: name + "_TIMEOUT"}
	}
	return creation{status: http.StatusBadGateway, code: "INVALID_" + name + "_RESPONSE"}
}
