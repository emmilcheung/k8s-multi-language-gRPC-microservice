package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/labstack/echo/v4"
)

// bindBody binds like c.Bind, but also refuses a JSON body with anything after
// its value. Bind decodes the first value and ignores the rest.
func bindBody(c echo.Context, into any) error {
	req := c.Request()
	mediaType, _, _ := strings.Cut(req.Header.Get(echo.HeaderContentType), ";")
	if strings.TrimSpace(mediaType) == echo.MIMEApplicationJSON {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return err
		}
		if len(body) > 0 && !json.Valid(body) {
			return errors.New("body is not a single JSON value")
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	return c.Bind(into)
}
