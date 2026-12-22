/*
Copyright 2024 Flant JSC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package config

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/deckhouse/sds-common-lib/logger"
	"github.com/deckhouse/sds-common-lib/monitoring"
	"github.com/deckhouse/state-snapshotter/images/state-snapshotter-controller/pkg/consts"
)

const (
	ControllerNamespaceEnv               = "CONTROLLER_NAMESPACE"
	HardcodedControllerNS                = consts.ModuleNamespace
	ControllerName                       = "controller"
	DefaultHealthProbeBindAddressEnvName = "HEALTH_PROBE_BIND_ADDRESS"
	DefaultHealthProbeBindAddress        = ":8081"
	DefaultRequeueStorageClassInterval   = 10
	DefaultRequeueNodeSelectorInterval   = 10
	// Manifest capture defaults (TZ section 7)
	DefaultMaxChunkSizeBytes = 800000           // 800KB (TZ: maxChunkSizeBytes)
	DefaultTTL               = 10 * time.Minute // 10 minutes (TZ: defaultTTL)
	DefaultTTLStr            = "10m"            // String representation for annotation
	ConfigMapName            = consts.ConfigMapName

	// DefaultSnapshotTTLAfterDelete disables data retention after deletion for new snapshots.
	// Set snapshotTtlAfterDelete to a positive duration to enable retention.
	DefaultSnapshotTTLAfterDelete time.Duration = 0
	// EnvSnapshotTTLAfterDelete names the optional retention override. Zero disables retention.
	EnvSnapshotTTLAfterDelete = "STATE_SNAPSHOTTER_SNAPSHOT_TTL_AFTER_DELETE"
)

type Options struct {
	Loglevel                            logger.Verbosity
	RequeueStorageClassInterval         time.Duration
	RequeueNodeLabelsReconcilerInterval time.Duration
	HealthProbeBindAddress              string
	// MetricsBindAddress is where the manager serves /metrics, injected via
	// METRICS_BIND_ADDRESS from Helm.
	MetricsBindAddress  string
	ControllerNamespace string
	// Manifest capture config (TZ section 7)
	MaxChunkSizeBytes int64
	DefaultTTL        time.Duration
	DefaultTTLStr     string // String representation for annotation (e.g., "168h", "7d")

	// SnapshotTTLAfterDelete sets how long new snapshots keep their data after deletion.
	// Zero disables retention. Empty or invalid settings use [DefaultSnapshotTTLAfterDelete].
	SnapshotTTLAfterDelete time.Duration
}

// defaultMetricsBindAddress keeps the endpoint on loopback when the chart says
// nothing: the fleet-wide fallback is the wildcard ":8080", which would answer
// unauthenticated on the pod IP.
const defaultMetricsBindAddress = "127.0.0.1:8080"

func NewConfig() *Options {
	var opts Options

	opts.Loglevel = logger.VerbosityFromEnv(logger.InfoLevel)

	opts.MetricsBindAddress = monitoring.BindAddressFromEnvOr(defaultMetricsBindAddress)

	opts.HealthProbeBindAddress = os.Getenv(DefaultHealthProbeBindAddressEnvName)
	if opts.HealthProbeBindAddress == "" {
		opts.HealthProbeBindAddress = DefaultHealthProbeBindAddress
	}

	opts.ControllerNamespace = os.Getenv(ControllerNamespaceEnv)
	if opts.ControllerNamespace == "" {
		namespace, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
		if err != nil {
			log.Printf("Failed to get namespace from filesystem: %v", err)
			log.Printf("Using hardcoded namespace: %s", HardcodedControllerNS)
			opts.ControllerNamespace = HardcodedControllerNS
		} else {
			log.Printf("Got namespace from filesystem: %s", string(namespace))
			opts.ControllerNamespace = string(namespace)
		}
	}

	opts.RequeueStorageClassInterval = DefaultRequeueStorageClassInterval
	opts.RequeueNodeLabelsReconcilerInterval = DefaultRequeueNodeSelectorInterval

	// Manifest capture defaults (TZ section 7)
	opts.MaxChunkSizeBytes = DefaultMaxChunkSizeBytes
	opts.DefaultTTL = DefaultTTL
	opts.DefaultTTLStr = formatDurationForAnnotation(DefaultTTL)

	opts.SnapshotTTLAfterDelete = resolveSnapshotTTLAfterDelete()
	return &opts
}

func resolveSnapshotTTLAfterDelete() time.Duration {
	if d, ok := nonNegativeDurationFromEnv(EnvSnapshotTTLAfterDelete); ok {
		return d
	}
	return DefaultSnapshotTTLAfterDelete
}

func nonNegativeDurationFromEnv(key string) (time.Duration, bool) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return 0, false
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		log.Printf("Invalid %s (%q): %v", key, v, err)
		return 0, false
	}
	if d < 0 {
		return 0, false
	}
	return d, true
}

// LoadFromConfigMap loads controller configuration from ConfigMap data and updates Options
// This allows runtime configuration updates without restart
// ConfigMap fields:
//   - maxChunkSizeBytes: maximum chunk size in bytes (e.g., "800000")
//   - defaultTTL: default TTL duration (e.g., "10m", "1h", "168h")
func (opts *Options) LoadFromConfigMap(configMapData map[string]string) {
	// maxChunkSizeBytes
	if val, ok := configMapData["maxChunkSizeBytes"]; ok {
		if size, err := strconv.ParseInt(val, 10, 64); err == nil && size > 0 {
			opts.MaxChunkSizeBytes = size
		}
	}

	// defaultTTL
	if val, ok := configMapData["defaultTTL"]; ok {
		if duration, err := time.ParseDuration(val); err == nil && duration > 0 {
			opts.DefaultTTL = duration
			opts.DefaultTTLStr = formatDurationForAnnotation(duration)
		}
	}
}

// formatDurationForAnnotation formats duration as a readable string for annotation
// Examples: 10m, 1h, 168h, 7d
func formatDurationForAnnotation(d time.Duration) string {
	// Round to nearest minute for readability
	minutes := int(d.Round(time.Minute).Minutes())
	if minutes < 60 {
		return fmt.Sprintf("%dm", minutes)
	}
	hours := minutes / 60
	remainingMinutes := minutes % 60
	if remainingMinutes == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh%dm", hours, remainingMinutes)
}
