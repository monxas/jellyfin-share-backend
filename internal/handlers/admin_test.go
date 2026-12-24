package handlers

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jellyfin-share/jellyfin-share-backend/internal/models"
)

func TestAuditNeverContainsPassword(t *testing.T) {
	password := "hunter2"
	b, err := json.Marshal(auditableUpdates(models.UpdateShareRequest{Password: &password}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), password) || !strings.Contains(string(b), `"passwordChanged":true`) {
		t.Errorf("unexpected audit details: %s", b)
	}
}
