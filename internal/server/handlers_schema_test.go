package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/herliansyah/sqlfox/internal/driver"
)

type stubFastCatalogSession struct {
	driver.Session
	fn func(ctx context.Context) (map[string][]driver.TableMetadata, error)
}

func (s *stubFastCatalogSession) InspectFastCatalog(ctx context.Context) (map[string][]driver.TableMetadata, error) {
	return s.fn(ctx)
}

func TestHandleGetFastCatalog(t *testing.T) {
	tests := []struct {
		name       string
		fn         func(ctx context.Context) (map[string][]driver.TableMetadata, error)
		wantStatus int
	}{
		{
			name: "deadline exceeded returns 504",
			fn: func(ctx context.Context) (map[string][]driver.TableMetadata, error) {
				deadline, ok := ctx.Deadline()
				if !ok {
					t.Fatal("expected deadline on context")
				}
				if rem := time.Until(deadline); rem < 25*time.Second || rem > 31*time.Second {
					t.Fatalf("expected ~30s timeout, got %v", rem)
				}
				return nil, fmt.Errorf("failed to inspect catalog tables: %w", context.DeadlineExceeded)
			},
			wantStatus: http.StatusGatewayTimeout,
		},
		{
			name: "generic error returns 500",
			fn: func(ctx context.Context) (map[string][]driver.TableMetadata, error) {
				return nil, errors.New("boom")
			},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "success returns 200",
			fn: func(ctx context.Context) (map[string][]driver.TableMetadata, error) {
				return map[string][]driver.TableMetadata{"app": {{Name: "users"}}}, nil
			},
			wantStatus: http.StatusOK,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sm := NewSessionManager(nil, "")
			sm.sessions["c1"] = &ActiveSession{
				ID:      "c1",
				Session: &stubFastCatalogSession{fn: tc.fn},
			}
			srv := &Server{sessionMgr: sm}

			req := httptest.NewRequest(http.MethodGet, "/api/session/c1/fast-catalog", nil)
			req.SetPathValue("id", "c1")
			w := httptest.NewRecorder()

			srv.handleGetFastCatalog(w, req)

			if w.Code != tc.wantStatus {
				t.Fatalf("got status %d, want %d (body: %s)", w.Code, tc.wantStatus, w.Body.String())
			}
		})
	}
}
