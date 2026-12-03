package confidence

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"google.golang.org/protobuf/encoding/protojson"
)

// Backend limit for a single telemetry upload, measured in uploaded JSON bytes.
const telemetryMaxBytes = 768 * 1024

type TelemetryUploader interface {
	upload(ctx context.Context, monitoring *ProtoMonitoring)
}

type HttpTelemetryUploader struct {
	Client *http.Client
	Config APIConfig
	Logger Logger
}

func NewHttpTelemetryUploader(config APIConfig, logger Logger) HttpTelemetryUploader {
	return HttpTelemetryUploader{
		Client: &http.Client{
			Timeout: config.EventTimeout,
		},
		Config: config,
		Logger: logger,
	}
}

// Enum numbers keep the payload independent of the enum value names on the backend.
var telemetryJSON = protojson.MarshalOptions{UseEnumNumbers: true}

type telemetryUploadRequest struct {
	ClientSecret string          `json:"clientSecret"`
	Monitoring   json.RawMessage `json:"monitoring"`
}

func (u HttpTelemetryUploader) upload(ctx context.Context, monitoring *ProtoMonitoring) {
	monitoringJSON, err := telemetryJSON.Marshal(monitoring)
	if err != nil {
		return
	}
	body, err := json.Marshal(telemetryUploadRequest{ClientSecret: u.Config.APIKey, Monitoring: monitoringJSON})
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/v1/telemetry:upload", u.Config.APIResolveBaseUrl), bytes.NewBuffer(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := u.Client.Do(req)
	if err != nil {
		u.Logger.Warn("Failed to perform telemetry upload request", "error", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		u.Logger.Warn("Failed to upload telemetry", "status", resp.Status)
	}
}

func newMonitoring(traces []*ProtoLibraryTraces_ProtoTrace) *ProtoMonitoring {
	return &ProtoMonitoring{
		Platform: ProtoPlatform_PROTO_PLATFORM_GO,
		LibraryTraces: []*ProtoLibraryTraces{
			{
				Library:        ProtoLibraryTraces_PROTO_LIBRARY_CONFIDENCE,
				LibraryVersion: SDK_VERSION,
				Traces:         traces,
			},
		},
	}
}

// Size of the upload body without any traces; each trace adds its JSON size plus a separator.
func telemetryEnvelopeBytes(clientSecret string) int {
	m, _ := telemetryJSON.Marshal(newMonitoring(nil))
	b, _ := json.Marshal(telemetryUploadRequest{ClientSecret: clientSecret, Monitoring: m})
	return len(b) + len(`,"traces":[]`)
}

func traceJSONBytes(trace *ProtoLibraryTraces_ProtoTrace) int {
	b, err := telemetryJSON.Marshal(trace)
	if err != nil {
		return 0
	}
	return len(b) + 1
}
