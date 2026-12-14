package drivers

import "database/sql"

// scanCells reads the current row as grid cells. SQL NULL becomes "NULL&" and
// the empty string "EMPTY&", so the two stay distinguishable on screen.
func scanCells(rows *sql.Rows, n int) ([]string, error) {
	values := make([]sql.NullString, n)
	dest := make([]any, n)
	for i := range values {
		dest[i] = &values[i]
	}
	if err := rows.Scan(dest...); err != nil {
		return nil, err
	}
	row := make([]string, n)
	for i, v := range values {
		switch {
		case !v.Valid:
			row[i] = "NULL&"
		case v.String == "":
			row[i] = "EMPTY&"
		default:
			row[i] = v.String
		}
	}
	return row, nil
}
