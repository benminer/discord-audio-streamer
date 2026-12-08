package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"beatbot/handlers"
	"github.com/gin-gonic/gin"
)

func TestDiscordInteractionRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate test key: %v", err)
	}
	manager := &handlers.Manager{PublicKey: hex.EncodeToString(publicKey)}
	router := gin.New()
	registerDiscordInteractionRoute(router, manager)

	tests := []struct {
		name       string
		body       string
		validSig   bool
		wantStatus int
		wantBody   string
	}{
		{name: "malformed JSON", body: `{"type":`, validSig: true, wantStatus: http.StatusBadRequest, wantBody: `"Failed to parse interaction"`},
		{name: "ping", body: `{"type":1}`, validSig: true, wantStatus: http.StatusOK, wantBody: `{"type":1}`},
		{name: "invalid signature", body: `{"type":1}`, validSig: false, wantStatus: http.StatusUnauthorized, wantBody: `"Invalid request signature"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const timestamp = "1730000000"
			signature := make([]byte, ed25519.SignatureSize)
			if tt.validSig {
				signature = ed25519.Sign(privateKey, []byte(timestamp+tt.body))
			}
			req := httptest.NewRequest(http.MethodPost, "/discord/interactions", strings.NewReader(tt.body))
			req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(signature))
			req.Header.Set("X-Signature-Timestamp", timestamp)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)

			if response.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body: %s", response.Code, tt.wantStatus, response.Body.String())
			}
			if !strings.Contains(response.Body.String(), tt.wantBody) {
				t.Errorf("body = %q, want it to contain %q", response.Body.String(), tt.wantBody)
			}
		})
	}
}
