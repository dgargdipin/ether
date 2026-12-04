package extras

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

func TestOperatorPolicyDisablesDownloader(t *testing.T) {
	t.Setenv(operatorpolicy.DisableEnv, "external-commands")
	policy, _, err := operatorpolicy.Load()
	if err != nil {
		t.Fatal(err)
	}
	d := NewDownloader(DownloaderOptions{OperatorPolicy: policy, LookPath: func(string) (string, error) {
		t.Fatal("disabled resolver looked up an executable")
		return "", nil
	}})
	if status, err := d.Install(context.Background(), false); !errors.Is(err, operatorpolicy.ErrDisabled) || status.CanInstall || status.Available {
		t.Fatalf("install status %+v, error %v", status, err)
	}
	svc := New(Options{OperatorPolicy: policy, ToolsDir: t.TempDir()})
	defer svc.Close()
	if status, err := svc.Downloader().Install(t.Context(), false); !errors.Is(err, operatorpolicy.ErrDisabled) || status.CanInstall {
		t.Fatalf("fallback downloader install status %+v, error %v", status, err)
	}
	if _, err := svc.resolveCommand(context.Background(), Extra{}); !errors.Is(err, operatorpolicy.ErrDisabled) {
		t.Fatalf("resolver error %v", err)
	}
}
