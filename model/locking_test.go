package model

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/utils/tests"
)

type rowLockTestDialector struct {
	tests.DummyDialector
	name string
}

func (d rowLockTestDialector) Name() string { return d.name }

// Use a dummy SQL builder because real SQLite drivers strip FOR UPDATE and
// would hide a lock clause incorrectly added by the helper.
func TestLockForUpdateEmitsRowLock(t *testing.T) {
	for _, dialect := range []string{"mysql", "postgres", "sqlite"} {
		t.Run(dialect, func(t *testing.T) {
			db, err := gorm.Open(rowLockTestDialector{name: dialect}, &gorm.Config{DryRun: true})
			require.NoError(t, err)
			var rows []Redemption
			query := lockForUpdate(db).Where("id = ?", 1).Find(&rows)
			require.NoError(t, query.Error)
			if dialect == "sqlite" {
				assert.NotContains(t, query.Statement.SQL.String(), "FOR UPDATE")
			} else {
				assert.Contains(t, query.Statement.SQL.String(), "FOR UPDATE")
			}
		})
	}
}
