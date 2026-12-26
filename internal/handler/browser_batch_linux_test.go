package handler

import (
	"testing"

	"github.com/openvibely/openvibely/internal/testutil"
)

func TestMain(m *testing.M) {
	var batch testutil.ChromeBatch
	batchedLivePage = batch.WithURL
	m.Run()
	if err := batch.Close(); err != nil {
		panic(err)
	}
}
