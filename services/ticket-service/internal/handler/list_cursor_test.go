package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"
)

// Older clients may attempt REST after a ranked continuation fails.
func TestListRejectsIncompatibleCursorBeforeReadingMongo(t *testing.T) {
	for _, cursor := range []string{"os:1.25:show", "junk", "123:"} {
		req := httptest.NewRequest(http.MethodGet, "/api/tickets?after="+cursor, http.NoBody)
		rec := httptest.NewRecorder()
		require.NoError(t, (&TicketHandler{}).List(echo.New().NewContext(req, rec)))
		require.Equal(t, http.StatusBadRequest, rec.Code)
	}
}

func TestListRejectsAnUnknownCategoryBeforeReadingMongo(t *testing.T) {
	for _, category := range []string{"JAZZ", "concert", "CONCERT,", "CONCERT,JAZZ"} {
		req := httptest.NewRequest(http.MethodGet, "/api/tickets?category="+category, http.NoBody)
		rec := httptest.NewRecorder()
		require.NoError(t, (&TicketHandler{}).List(echo.New().NewContext(req, rec)))
		require.Equal(t, http.StatusBadRequest, rec.Code, category)
	}
}
