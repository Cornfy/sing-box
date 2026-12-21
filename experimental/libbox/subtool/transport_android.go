//go:build android && !cgo

package subtool

import (
	"net/http"

	"github.com/sagernet/sing-box/experimental/libbox/subtool/internal/dnsproxyd"
)

func subscriptionTransport() http.RoundTripper {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = dnsproxyd.DialContext
	return tr
}
