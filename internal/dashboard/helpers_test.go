package dashboard_test

import "strconv"

// itoa writes an id as it appears in a URL.
func itoa(id int64) string {
	return strconv.FormatInt(id, 10)
}
