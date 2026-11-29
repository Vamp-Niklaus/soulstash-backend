package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"soulstash/internal/domain"
	"soulstash/internal/handler"
	"soulstash/internal/platform/kartoons"
	"soulstash/internal/service"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
)

func TestAdminHandler_UnauthorizedWithoutToken(t *testing.T) {
	jwtSecret := "adminsecret123"
	adminH := handler.NewAdminHandler(nil, nil, nil, nil, nil, jwtSecret)

	r := chi.NewRouter()
	adminH.RegisterRoutes(r)

	req := httptest.NewRequest(http.MethodGet, "/adult-criteria", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected status 401 Unauthorized, got %d", w.Code)
	}
}

func TestAdminHandler_ForbiddenForNonAdminUser(t *testing.T) {
	jwtSecret := "adminsecret123"
	mockRepo := newMockUserRepo()
	mockRepo.users["stduser"] = &domain.User{
		Username: "stduser",
		Admin:    false,
	}

	adultEngine := service.NewAdultDecisionEngine()
	adminH := handler.NewAdminHandler(mockRepo, adultEngine, nil, nil, nil, jwtSecret)

	r := chi.NewRouter()
	adminH.RegisterRoutes(r)

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"userId":   "stduser",
		"username": "stduser",
		"exp":      time.Now().Add(time.Hour).Unix(),
	})
	tokenStr, _ := token.SignedString([]byte(jwtSecret))

	req := httptest.NewRequest(http.MethodGet, "/adult-criteria", nil)
	req.Header.Set("Authorization", "Bearer "+tokenStr)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected status 403 Forbidden, got %d", w.Code)
	}
}

func TestAdminHandler_GetDecisionTreeAuthorized(t *testing.T) {
	jwtSecret := "adminsecret123"
	mockRepo := newMockUserRepo()
	mockRepo.users["adminuser"] = &domain.User{
		Username: "adminuser",
		Admin:    true,
	}

	adultEngine := service.NewAdultDecisionEngine()
	adminH := handler.NewAdminHandler(mockRepo, adultEngine, nil, nil, nil, jwtSecret)

	r := chi.NewRouter()
	adminH.RegisterRoutes(r)

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"userId":   "adminuser",
		"username": "adminuser",
		"exp":      time.Now().Add(time.Hour).Unix(),
	})
	tokenStr, _ := token.SignedString([]byte(jwtSecret))

	req := httptest.NewRequest(http.MethodGet, "/adult-criteria", nil)
	req.Header.Set("Authorization", "Bearer "+tokenStr)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200 OK, got %d", w.Code)
	}

	var res map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if _, ok := res["tree"]; !ok {
		t.Errorf("expected tree field in response")
	}
}

func TestAdminHandler_KartoonsTokensGetAndPut(t *testing.T) {
	prev := kartoons.Default.Status()
	t.Cleanup(func() {
		_ = kartoons.Default.SetAllTokens(t.Context(), prev.AccessToken, prev.RefreshToken, prev.StremioToken)
	})

	jwtSecret := "adminsecret123"
	mockRepo := newMockUserRepo()
	mockRepo.users["adminuser"] = &domain.User{
		Username: "adminuser",
		Admin:    true,
	}

	adminH := handler.NewAdminHandler(mockRepo, service.NewAdultDecisionEngine(), nil, nil, nil, jwtSecret)
	r := chi.NewRouter()
	adminH.RegisterRoutes(r)

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"userId":   "adminuser",
		"username": "adminuser",
		"exp":      time.Now().Add(time.Hour).Unix(),
	})
	tokenStr, _ := token.SignedString([]byte(jwtSecret))

	// Save full manifest URL (stremio_token only, keeping access/refresh empty -> preserves previous)
	putReq := httptest.NewRequest(
		http.MethodPut,
		"/kartoons-tokens",
		strings.NewReader(`{"stremio_token":"https://api.kartoons.to/api/stremio/manifest.json?token=TEST_TOK_998877"}`),
	)
	putReq.Header.Set("Authorization", "Bearer "+tokenStr)
	putReq.Header.Set("Content-Type", "application/json")
	putW := httptest.NewRecorder()
	r.ServeHTTP(putW, putReq)

	if putW.Code != http.StatusOK {
		t.Fatalf("PUT /kartoons-tokens expected 200 OK, got %d: %s", putW.Code, putW.Body.String())
	}

	var view map[string]any
	if err := json.Unmarshal(putW.Body.Bytes(), &view); err != nil {
		t.Fatalf("failed to decode PUT response: %v", err)
	}
	if view["stremio_token_masked"] != "••••••••998877" {
		t.Fatalf("expected masked token ••••••••998877, got %v", view["stremio_token_masked"])
	}
	if tok, _ := kartoons.Default.StremioToken(); tok != "TEST_TOK_998877" {
		t.Fatalf("expected manager StremioToken TEST_TOK_998877, got %q", tok)
	}

	// Verify GET returns same masked field and never leaks full token
	getReq := httptest.NewRequest(http.MethodGet, "/kartoons-tokens", nil)
	getReq.Header.Set("Authorization", "Bearer "+tokenStr)
	getW := httptest.NewRecorder()
	r.ServeHTTP(getW, getReq)

	if getW.Code != http.StatusOK {
		t.Fatalf("GET /kartoons-tokens expected 200 OK, got %d", getW.Code)
	}
	if strings.Contains(getW.Body.String(), "TEST_TOK_998877") {
		t.Fatalf("GET /kartoons-tokens leaked raw Stremio token: %s", getW.Body.String())
	}
}
