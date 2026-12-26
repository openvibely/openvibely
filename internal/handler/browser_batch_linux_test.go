package handler

import (
	"errors"
	"testing"

	"github.com/openvibely/openvibely/internal/testutil"
)

func TestMain(m *testing.M) {
	var batch, models testutil.ChromeBatch
	batchedLivePage = batch.WithURL
	batchedModelPage = models.WithURL
	m.Run()
	if err := errors.Join(batch.Close(), models.Close()); err != nil {
		panic(err)
	}
}
