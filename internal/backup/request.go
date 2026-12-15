package backup

import (
	"context"
	"database/sql"
)

// RecordRequestTx leaves a queryable reference even if the process exits
// after the business commit and before HTTP has serialized its response.
func RecordRequestTx(ctx context.Context, tx *sql.Tx, kind, id string) error {
	k := RequestKey(ctx)
	if k == "" {
		return nil
	}
	data := map[string]string{"kind": kind, "result_id": id, kind + "_id": id}
	_, err := tx.ExecContext(ctx, "UPDATE backup_requests SET status=202,result_json=? WHERE request_key=? AND status=0", jsonText(map[string]any{"data": data}), k)
	return err
}
