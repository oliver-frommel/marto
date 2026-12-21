package postgres_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/sarcastic-metal/sarcastic/internal/domain"
	"github.com/sarcastic-metal/sarcastic/internal/store"
	"github.com/sarcastic-metal/sarcastic/internal/store/postgres"
)

// Compile-time interface assertions ensuring postgres.Store satisfies both SQLBacked and SyncClaimer.
var (
	_ store.SQLBacked   = (*postgres.Store)(nil)
	_ store.SyncClaimer = (*postgres.Store)(nil)
)

func TestPostgresStoreIntegration(t *testing.T) {
	dsn := os.Getenv("SARCASTIC_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("SARCASTIC_TEST_POSTGRES_DSN not set; skipping live PostgreSQL integration test")
	}

	ctx := context.Background()
	st, err := postgres.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("postgres.Open: %v", err)
	}
	defer st.Close()

	node := &domain.Node{
		UUID:           "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa",
		Name:           "pg-test-node",
		Driver:         "idrac-redfish",
		ProvisionState: domain.StateAvailable,
		CreatedAt:      time.Now().UTC(),
	}
	_ = st.DeleteNode(ctx, node.UUID)
	if err := st.CreateNode(ctx, node); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	defer func() { _ = st.DeleteNode(ctx, node.UUID) }()

	claimed, err := st.ClaimNodesForPowerSync(ctx, 10, time.Minute)
	if err != nil || len(claimed) == 0 {
		t.Fatalf("ClaimNodesForPowerSync: len=%d err=%v", len(claimed), err)
	}
}
