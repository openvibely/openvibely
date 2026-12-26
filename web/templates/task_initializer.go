package templates

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"strings"

	"github.com/a-h/templ"
)

type taskInitKey struct{}

// TaskInitializer wraps a single static inline script. Run it at its original
// location every time, including document.currentScript lookups. The browser
// can request just the call if it already holds that exact function body.
func TaskInitializer() templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, out io.Writer) error {
		var b strings.Builder
		if err := templ.GetChildren(ctx).Render(templ.ClearChildren(ctx), &b); err != nil {
			return err
		}
		source, start := strings.CutPrefix(b.String(), "<script>")
		source, end := strings.CutSuffix(source, "</script>")
		if !start || !end || strings.Contains(source, "</script>") {
			_, err := io.WriteString(out, b.String())
			return err
		}
		digest := sha256.Sum256([]byte(source))
		key := fmt.Sprintf("%x", digest[:16])
		known, _ := ctx.Value(taskInitKey{}).(string)
		if strings.Contains(","+known+",", ","+key+",") {
			_, err := fmt.Fprintf(out, `<script>window.ovTaskInitializers["%s"]();</script>`, key)
			return err
		}
		_, err := fmt.Fprintf(out, `<script>(window.ovTaskInitializers ??= Object.create(null))["%[1]s"] = function(){%[2]s
};window.ovTaskInitializers["%[1]s"]();</script>`, key, source)
		return err
	})
}
