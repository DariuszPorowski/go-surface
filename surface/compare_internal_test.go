package surface

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/dariuszporowski/go-surface/internal/diff"
	"github.com/dariuszporowski/go-surface/internal/testutil"
)

// TestCompleteReportNeverAccompaniesError injects engine outcomes that the
// engines themselves never produce, so the library guarantee holds even if an
// engine regresses.
func TestCompleteReportNeverAccompaniesError(t *testing.T) {
	defer func(original func(context.Context, diff.Request) (*diff.Result, error)) { analyzeInProcess = original }(analyzeInProcess)
	contract := func() *diff.Result {
		var r diff.Result
		if err := json.Unmarshal(testutil.ContractJSON(t), &r); err != nil {
			t.Fatal(err)
		}
		if r.Status != diff.Complete {
			t.Fatal("contract fixture must be a complete report")
		}
		return &r
	}
	directory := t.TempDir()
	request := Request{Old: DirectorySource(directory), New: DirectorySource(directory)}
	for _, tc := range []struct {
		name   string
		report bool
		err    error
		status Status
		cause  string
	}{
		{"clean", true, nil, StatusComplete, ""},
		{"error", true, errors.New("injected failure"), StatusError, "execution.error"},
		{"canceled", true, context.Canceled, StatusError, "execution.canceled"},
		{"no-report", false, errors.New("injected failure"), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			analyzeInProcess = func(context.Context, diff.Request) (*diff.Result, error) {
				if !tc.report {
					return nil, tc.err
				}
				return contract(), tc.err
			}
			result, err := Compare(context.Background(), request)
			if !errors.Is(err, tc.err) || (result == nil) == tc.report {
				t.Fatalf("result=%v err=%v", result, err)
			}
			if result == nil {
				return
			}
			if result.Status != tc.status || result.Validate() != nil {
				t.Fatalf("status=%s validate=%v", result.Status, result.Validate())
			}
			if tc.cause != "" && (result.APIChange != APIChangeUnknown || result.ExitCode() != 2 ||
				!slices.ContainsFunc(result.Diagnostics, func(d Diagnostic) bool { return d.Code == tc.cause })) {
				t.Fatalf("failed run certified: %+v", result)
			}
		})
	}
}
