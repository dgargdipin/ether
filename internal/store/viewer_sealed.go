package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
)

type viewerMergeSealerKey struct{}

// RegisterViewerSealedTable moves a table keyed by user_id, re-sealing its
// credential fields. The destination row wins a collision. beforeMove can
// update related state when a source row will move. By default fields
// are bound to table, column, user ID, and the optional binding column's value.
func RegisterViewerSealedTable(component, table, bindingColumn string, fieldContext func(id int64, column, binding string) []string, beforeMove ViewerMergeFunc, fields ...string) {
	t := quoteIdent(table)
	if fieldContext == nil {
		fieldContext = func(id int64, column, binding string) []string {
			parts := []string{table, column, config.FieldContext(id)}
			if bindingColumn != "" {
				parts = append(parts, binding)
			}
			return parts
		}
	}
	columns := make([]string, 0, len(fields)+1)
	assignments := []string{"user_id=?"}
	for _, field := range fields {
		column := quoteIdent(field)
		columns = append(columns, column)
		assignments = append(assignments, column+"=?")
	}
	if bindingColumn != "" {
		columns = append(columns, quoteIdent(bindingColumn))
	}
	match := `SELECT 1 FROM ` + t + ` WHERE user_id=?`
	registerViewerPurge(component, []string{table}, false, match, func(ctx context.Context, tx *sql.Tx, id int64) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM `+t+` WHERE user_id=?`, id)
		return err
	})
	merge := func(ctx context.Context, tx *sql.Tx, fromID, intoID int64) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+t+` WHERE user_id=? AND EXISTS (`+match+`)`, fromID, intoID); err != nil {
			return err
		}
		values := make([]string, len(columns))
		dest := make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		err := tx.QueryRowContext(ctx, `SELECT `+strings.Join(columns, ",")+` FROM `+t+` WHERE user_id=?`, fromID).Scan(dest...)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		binding := ""
		if bindingColumn != "" {
			binding = values[len(fields)]
		}
		args := []any{intoID}
		for i, field := range fields {
			sealed, err := resealViewerField(ctx, values[i], fieldContext(fromID, field, binding), fieldContext(intoID, field, binding))
			if err != nil {
				return err
			}
			args = append(args, sealed)
		}
		args = append(args, fromID)
		if beforeMove != nil {
			if err := beforeMove(ctx, tx, fromID, intoID); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE `+t+` SET `+strings.Join(assignments, ",")+` WHERE user_id=?`, args...)
		return err
	}
	viewerMu.Lock()
	viewerMerges = append(viewerMerges, viewerChange{component: component, tables: []string{table}, match: match, apply: merge})
	viewerMu.Unlock()
}

// MoveViewerSealedRows moves rows with globally unique keys and one sealed
// field. selectRows takes the source viewer and returns key and ciphertext.
// updateRow takes the destination viewer, new ciphertext, source viewer,
// key and old ciphertext, in that order.
func MoveViewerSealedRows(ctx context.Context, tx *sql.Tx, selectRows, updateRow string, fromID, intoID int64, fieldContext func(int64, string) []string) error {
	rows, err := tx.QueryContext(ctx, selectRows, fromID)
	if err != nil {
		return err
	}
	type record struct{ key, ciphertext string }
	var records []record
	for rows.Next() {
		var r record
		if err := rows.Scan(&r.key, &r.ciphertext); err != nil {
			rows.Close()
			return err
		}
		records = append(records, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range records {
		sealed, err := resealViewerField(ctx, r.ciphertext, fieldContext(fromID, r.key), fieldContext(intoID, r.key))
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, updateRow, intoID, sealed, fromID, r.key, r.ciphertext)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("A viewer credential changed during the merge. Try again.")
		}
	}
	return nil
}

func resealViewerField(ctx context.Context, sealed string, oldContext, newContext []string) (string, error) {
	sealer, _ := ctx.Value(viewerMergeSealerKey{}).(config.FieldSealer)
	plain, _, err := config.OpenWith(sealer, sealed, oldContext...)
	if err != nil {
		return "", err
	}
	return config.SealWith(sealer, plain, newContext...)
}
