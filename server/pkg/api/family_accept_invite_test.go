package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ente/museum/ente"
	"github.com/ente/museum/ente/cache"
	"github.com/ente/museum/internal/testutil"
	museumcontroller "github.com/ente/museum/pkg/controller"
	familycontroller "github.com/ente/museum/pkg/controller/family"
	"github.com/ente/museum/pkg/controller/usercache"
	"github.com/ente/museum/pkg/repo"
	storagebonusrepo "github.com/ente/museum/pkg/repo/storagebonus"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type familyHTTPResponse struct {
	code int
	body string
}

// TestAcceptInviteDoesNotOverwriteConcurrentRevoke exercises the public
// accept-invite and revoke-invite HTTP endpoints and forces the race where a
// revoke commits after accept-invite has read the invite as INVITED but before
// it updates the family row.
func TestAcceptInviteDoesNotOverwriteConcurrentRevoke(t *testing.T) {
	testutil.WithServerRoot(t)

	db := testutil.RequireTestDB(t)
	testutil.ResetTables(t, db)
	t.Cleanup(func() { testutil.ResetTables(t, db) })

	ctx := t.Context()
	adminID := testutil.InsertUser(t, db, testutil.UserFixture{
		UserID:       1,
		Email:        "family-admin@ente.com",
		CreationTime: 1,
	})
	memberID := testutil.InsertUser(t, db, testutil.UserFixture{
		UserID:       2,
		Email:        "family-member@ente.com",
		CreationTime: 1,
	})
	testutil.InsertSubscription(t, db, testutil.SubscriptionFixture{
		UserID:     adminID,
		Storage:    100 * 1024 * 1024 * 1024,
		ExpiryTime: 4102444800000000,
		ProductID:  "family-test-paid",
	})
	testutil.InsertSubscription(t, db, testutil.SubscriptionFixture{
		UserID:     memberID,
		Storage:    ente.FreePlanStorage,
		ExpiryTime: 4102444800000000,
		ProductID:  ente.FreePlanProductID,
	})

	userRepo := &repo.UserRepository{
		DB:                  db,
		SecretEncryptionKey: testutil.SecretEncryptionKey(),
		HashingKey:          testutil.HashingKey(),
	}
	familyRepo := &repo.FamilyRepository{DB: db}
	bonusRepo := &storagebonusrepo.Repository{DB: db}
	handler := &FamilyHandler{Controller: &familycontroller.Controller{
		BillingCtrl: &museumcontroller.BillingController{
			BillingRepo:      &repo.BillingRepository{DB: db},
			UserRepo:         userRepo,
			StorageBonusRepo: bonusRepo,
		},
		UserLookup: museumcontroller.NewUserLookupController(userRepo, nil),
		UserRepo:   userRepo,
		FamilyRepo: familyRepo,
		UserCacheCtrl: &usercache.Controller{
			StoreBonusRepo: bonusRepo,
			UserCache:      cache.NewUserCache(),
		},
	}}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/family/accept-invite", handler.AcceptInvite)
	router.DELETE("/family/revoke-invite/:id", handler.RevokeInvite)

	require.NoError(t, familyRepo.CreateFamily(ctx, adminID))
	const token = "accept-revoke-race-token"
	_, err := familyRepo.AddMemberInvite(ctx, adminID, memberID, token, nil)
	require.NoError(t, err)

	var familyID string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT id FROM families WHERE token = $1`, token).Scan(&familyID))

	// Hold a row lock on the pending invite so both HTTP requests queue on the
	// same UPDATE. Revoke is queued first, then accept.
	lockTx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = lockTx.Rollback() }()
	var lockedID string
	require.NoError(t, lockTx.QueryRowContext(ctx, `SELECT id FROM families WHERE token = $1 FOR UPDATE`, token).Scan(&lockedID))

	revokeCh := make(chan familyHTTPResponse, 1)
	go func() {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodDelete, "/family/revoke-invite/"+familyID, nil)
		request.Header.Set("X-Auth-User-ID", strconv.FormatInt(adminID, 10))
		router.ServeHTTP(recorder, request)
		revokeCh <- familyHTTPResponse{code: recorder.Code, body: recorder.Body.String()}
	}()

	waitForBlockedQuery(t, db, "%UPDATE families%admin_id = $2%", 1)

	acceptCh := make(chan familyHTTPResponse, 1)
	go func() {
		body, marshalErr := json.Marshal(ente.AcceptInviteRequest{Token: token})
		if marshalErr != nil {
			acceptCh <- familyHTTPResponse{code: -1, body: marshalErr.Error()}
			return
		}
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/family/accept-invite", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(recorder, request)
		acceptCh <- familyHTTPResponse{code: recorder.Code, body: recorder.Body.String()}
	}()

	waitForBlockedQuery(t, db, "%UPDATE families%token = $2%", 1)

	require.NoError(t, lockTx.Rollback())

	revokeResponse := waitForHTTPResponse(t, revokeCh, "revoke")
	acceptResponse := waitForHTTPResponse(t, acceptCh, "accept")

	require.Equal(t, http.StatusOK, revokeResponse.code, "revoke body: %s", revokeResponse.body)

	var status string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT status FROM families WHERE token = $1`, token).Scan(&status))
	require.Equal(t, string(ente.REVOKED), status)

	var familyAdminID sql.NullInt64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT family_admin_id FROM users WHERE user_id = $1`, memberID).Scan(&familyAdminID))
	require.False(t, familyAdminID.Valid, "revoked member must not join the family")

	require.Equal(t, http.StatusUnauthorized, acceptResponse.code, "accept body: %s", acceptResponse.body)
}

func waitForBlockedQuery(t *testing.T, db *sql.DB, pattern string, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var count int
		err := db.QueryRow(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database()
			  AND wait_event_type = 'Lock'
			  AND query ILIKE $1`, pattern).Scan(&count)
		require.NoError(t, err)
		if count >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	rows, err := db.Query(`SELECT coalesce(state, ''), coalesce(wait_event_type, ''), query
		FROM pg_stat_activity WHERE datname = current_database()`)
	require.NoError(t, err)
	defer rows.Close()
	var activity strings.Builder
	for rows.Next() {
		var state, waitEvent, query string
		require.NoError(t, rows.Scan(&state, &waitEvent, &query))
		activity.WriteString("\nstate=" + state + " wait=" + waitEvent + " query=" + query)
	}
	require.NoError(t, rows.Err())
	t.Fatalf("timed out waiting for %d blocked queries matching %q; activity:%s", want, pattern, activity.String())
}

func waitForHTTPResponse(t *testing.T, ch <-chan familyHTTPResponse, name string) familyHTTPResponse {
	t.Helper()
	select {
	case response := <-ch:
		return response
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s response", name)
		return familyHTTPResponse{}
	}
}
