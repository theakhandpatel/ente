package repo

import (
	"database/sql"
	"testing"

	"github.com/ente/museum/ente"
	"github.com/ente/museum/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestAcceptInviteRequiresPendingInvite(t *testing.T) {
	ctx := t.Context()
	token := "pending-invite-token"

	for _, status := range []ente.MemberStatus{ente.REVOKED, ente.DECLINED, ente.ACCEPTED} {
		t.Run(string(status), func(t *testing.T) {
			db := testutil.RequireTestDB(t)
			testutil.ResetTables(t, db)
			t.Cleanup(func() { testutil.ResetTables(t, db) })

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
			families := &FamilyRepository{DB: db}
			require.NoError(t, families.CreateFamily(ctx, adminID))
			_, err := families.AddMemberInvite(ctx, adminID, memberID, token, nil)
			require.NoError(t, err)

			_, err = db.ExecContext(ctx, `UPDATE families SET status = $1 WHERE token = $2`, status, token)
			require.NoError(t, err)

			err = families.AcceptInvite(ctx, adminID, memberID, token)
			require.ErrorIs(t, err, ente.ErrInvalidPassword)

			invite, err := families.GetInvite(token)
			require.NoError(t, err)
			require.Equal(t, status, invite.Status)

			var familyAdminID sql.NullInt64
			require.NoError(t, db.QueryRowContext(ctx, `SELECT family_admin_id FROM users WHERE user_id = $1`, memberID).Scan(&familyAdminID))
			require.False(t, familyAdminID.Valid)
		})
	}
}
