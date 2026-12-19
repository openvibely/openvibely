package sqlite

import (
	"database/sql/driver"
	"fmt"

	"golang.org/x/text/cases"
	sqlitedriver "modernc.org/sqlite"
)

func init() {
	// Register before any connections open, including pooled reader connections.
	// Fold is stateless and safe for concurrent use.
	fold := cases.Fold()
	sqlitedriver.MustRegisterDeterministicScalarFunction("task_title_casefold", 1,
		func(_ *sqlitedriver.FunctionContext, args []driver.Value) (driver.Value, error) {
			if args[0] == nil {
				return nil, nil
			}
			title, ok := args[0].(string)
			if !ok {
				return nil, fmt.Errorf("task_title_casefold requires text")
			}
			return fold.String(title), nil
		})
}
