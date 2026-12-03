package reporter

import (
	"context"
	"testing"

	"bisonai.com/orakl/node/pkg/testutil/testenv"
)

func TestFetchConfigs(t *testing.T) {
	configs, err := fetchConfigs()
	if err != nil || configs == nil || len(configs) == 0 {
		t.Fatalf("error getting configs: %v", err)
	}
}

func TestRunApp(t *testing.T) {
	testenv.Env(t, "SUBMISSION_PROXY_CONTRACT", "KAIA_PROVIDER_URL", "KAIA_REPORTER_PK")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := NewNodeApp().Run(ctx); err != nil {
		t.Fatalf("error running reporter: %v", err)
	}
}
