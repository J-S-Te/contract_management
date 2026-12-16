package temporalworker

import (
	"testing"

	"go.temporal.io/sdk/workflow"
)

func TestWorkerOptionsEnableDeploymentVersioning(t *testing.T) {
	options, err := WorkerOptions(VersioningConfig{Enabled: true, DeploymentName: "contract-management", BuildID: "contract-v2", Policy: "PINNED"})
	if err != nil {
		t.Fatalf("WorkerOptions() error = %v", err)
	}
	if !options.DeploymentOptions.UseVersioning || options.DeploymentOptions.Version.DeploymentName != "contract-management" || options.DeploymentOptions.Version.BuildID != "contract-v2" {
		t.Fatalf("deployment options = %#v", options.DeploymentOptions)
	}
	if options.DeploymentOptions.DefaultVersioningBehavior != workflow.VersioningBehaviorPinned {
		t.Fatalf("versioning behavior = %v", options.DeploymentOptions.DefaultVersioningBehavior)
	}
}

func TestWorkerOptionsRejectInvalidPolicy(t *testing.T) {
	if _, err := WorkerOptions(VersioningConfig{Enabled: true, DeploymentName: "contract-management", BuildID: "contract-v2", Policy: "latest"}); err == nil {
		t.Fatal("invalid versioning policy was accepted")
	}
}

// 回归（SA1019：worker.Options.BuildID → WorkerDeploymentOptions.Version）：未启用 Deployment
// 版本化时，BuildID 通过 Version.BuildID 表达且 UseVersioning 保持 false（旧 BuildID 路由语义）。
func TestWorkerOptionsWithoutDeploymentVersioningKeepsBuildIDRouting(t *testing.T) {
	options, err := WorkerOptions(VersioningConfig{Enabled: false, BuildID: "legacy-build-7"})
	if err != nil {
		t.Fatal(err)
	}
	if options.DeploymentOptions.UseVersioning {
		t.Fatal("UseVersioning must stay false when versioning is disabled")
	}
	if options.DeploymentOptions.Version.BuildID != "legacy-build-7" || options.DeploymentOptions.Version.DeploymentName != "" {
		t.Fatalf("legacy BuildID must be carried in DeploymentOptions.Version, got %#v", options.DeploymentOptions.Version)
	}
	if options.DeploymentOptions.DefaultVersioningBehavior != 0 {
		t.Fatalf("DefaultVersioningBehavior must stay unset when versioning is disabled, got %v", options.DeploymentOptions.DefaultVersioningBehavior)
	}
}
