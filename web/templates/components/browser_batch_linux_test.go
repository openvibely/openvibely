package components

import (
	"testing"

	"github.com/openvibely/openvibely/internal/testutil"
)

func TestMain(m *testing.M) {
	var batch testutil.ChromeBatch
	batchedComponentPage = batch.WithPage
	m.Run()
	if err := batch.Close(); err != nil {
		panic(err)
	}
}
