package worker

import (
	"net/url"
	"slices"
	"testing"

	"github.com/warpdotdev/oz-agent-worker/internal/types"
)

func TestPrepareStandbyTaskParamsPassesCredentialProxyURL(t *testing.T) {
	proxyURL, err := url.Parse("http://cred-proxy.internal:3128")
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	w := &Worker{
		ctx: t.Context(), config: Config{ServerRootURL: "https://staging.warp.dev"},
		credentialProxyURL: proxyURL,
	}
	params := w.prepareStandbyTaskParams(&types.PrewarmCreateMessage{
		SandboxID: "019f0000-0000-7000-8000-000000000001",
	})
	if !slices.Contains(params.EnvVars, "WARP_CREDENTIAL_PROXY_URL=http://cred-proxy.internal:3128") {
		t.Fatalf("expected WARP_CREDENTIAL_PROXY_URL in standby env vars, got %v", params.EnvVars)
	}

	wNoProxy := &Worker{ctx: t.Context(), config: Config{ServerRootURL: "https://staging.warp.dev"}}
	paramsNoProxy := wNoProxy.prepareStandbyTaskParams(&types.PrewarmCreateMessage{
		SandboxID: "019f0000-0000-7000-8000-000000000002",
	})
	for _, entry := range paramsNoProxy.EnvVars {
		if len(entry) >= len("WARP_CREDENTIAL_PROXY_URL=") && entry[:len("WARP_CREDENTIAL_PROXY_URL=")] == "WARP_CREDENTIAL_PROXY_URL=" {
			t.Fatalf("did not expect WARP_CREDENTIAL_PROXY_URL when unconfigured, got %q", entry)
		}
	}
}
