package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/A01L/Deferra/internal/config"
)

// client talks to the running service over the local API.
type client struct {
	cfg  *config.Config
	http *http.Client
	base string
}

func newClient(cfg *config.Config) *client {
	host := cfg.Listen
	if strings.HasPrefix(host, "localhost:") {
		host = "127.0.0.1:" + strings.TrimPrefix(host, "localhost:")
	}
	return &client{cfg: cfg, http: &http.Client{Timeout: 15 * time.Second}, base: "http://" + host}
}

type apiError struct {
	Code int
	Msg  string
}

func (e *apiError) Error() string { return fmt.Sprintf("%s (HTTP %d)", e.Msg, e.Code) }

var errDown = errors.New("service is not reachable")

func (c *client) do(method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w at %s (%v). Check: deferra status", errDown, c.cfg.Listen, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		return &apiError{resp.StatusCode, e.Error}
	}
	if out != nil {
		if raw, ok := out.(*json.RawMessage); ok {
			*raw = data
			return nil
		}
		return json.Unmarshal(data, out)
	}
	return nil
}

func loadConfig(path string) (*config.Config, error) {
	cfg, err := config.Load(path)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return nil, fmt.Errorf("cannot read %s: permission denied. Run with sudo, or add your user to the deferra group: sudo usermod -aG deferra $USER", path)
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("config %s not found. Is Deferra installed? Run ./install.sh from the repository, or pass --config", path)
		}
		return nil, err
	}
	return cfg, nil
}
