//go:build !windows && !darwin

package handler

import (
	"errors"
	"time"
)

func previewMeasurementSelfCPU() (time.Duration, error) {
	return 0, errors.New("native HEIC measurement requires macOS or Windows")
}
