package filecontent

import (
	"archive/zip"
	"io"
)

// readDocxOptionalPart returns nil for a missing part and a non-nil slice for
// a present (possibly empty) part. Duplicate and oversized parts use the caller's
// limit message; ZIP open and read errors are propagated unchanged.
func readDocxOptionalPart(z *zip.Reader, name string, limit int64, limitMessage string) ([]byte, error) {
	var data []byte
	for _, file := range z.File {
		if file.Name != name {
			continue
		}
		if data != nil || file.UncompressedSize64 > uint64(limit) {
			return nil, invalid(limitMessage)
		}
		r, err := file.Open()
		if err != nil {
			return nil, err
		}
		data, err = io.ReadAll(io.LimitReader(r, limit+1))
		r.Close()
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > limit {
			return nil, invalid(limitMessage)
		}
	}
	return data, nil
}
