package confidence

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestHttpResolveClient_TelemetryUploadedOnClose(t *testing.T) {
	var mu sync.Mutex
	var uploads [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("X-CONFIDENCE-TELEMETRY"))
		if r.URL.Path == "/v1/telemetry:upload" {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploads = append(uploads, body)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(ResolveResponse{})
	}))
	defer server.Close()

	client := NewHttpResolveClient(APIConfig{
		APIKey:            "test-key",
		APIResolveBaseUrl: server.URL,
		ResolveTimeout:    10 * time.Second,
		EventTimeout:      10 * time.Second,
	})

	for i := 0; i < 2; i++ {
		_, err := client.SendResolveRequest(context.Background(), testResolveRequest())
		assert.NoError(t, err)
	}
	assert.Empty(t, uploads, "telemetry must not upload before cap or Close")

	client.Close()

	assert.Equal(t, 1, len(uploads))
	var body struct {
		ClientSecret string          `json:"clientSecret"`
		Monitoring   json.RawMessage `json:"monitoring"`
	}
	assert.NoError(t, json.Unmarshal(uploads[0], &body))
	assert.Equal(t, "test-key", body.ClientSecret)
	var monitoring ProtoMonitoring
	assert.NoError(t, protojson.Unmarshal(body.Monitoring, &monitoring))
	assert.Equal(t, ProtoPlatform_PROTO_PLATFORM_GO, monitoring.Platform)
	assert.Equal(t, ProtoLibraryTraces_PROTO_LIBRARY_CONFIDENCE, monitoring.LibraryTraces[0].Library)
	assert.Equal(t, SDK_VERSION, monitoring.LibraryTraces[0].LibraryVersion)
	assert.Equal(t, 2, len(monitoring.LibraryTraces[0].Traces))
	assert.Equal(t, ProtoLibraryTraces_ProtoTrace_ProtoRequestTrace_PROTO_STATUS_SUCCESS,
		monitoring.LibraryTraces[0].Traces[0].GetRequestTrace().Status)

	client.Close()
	assert.Equal(t, 1, len(uploads), "Close with empty buffer must not upload")
}

type capturingTelemetryUploader struct {
	mu      sync.Mutex
	batches [][]*ProtoLibraryTraces_ProtoTrace
}

func (u *capturingTelemetryUploader) upload(_ context.Context, m *ProtoMonitoring) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.batches = append(u.batches, m.LibraryTraces[0].Traces)
}

func TestHttpResolveClient_TelemetryFlushesBeforeCrossingCap(t *testing.T) {
	uploader := &capturingTelemetryUploader{}
	client := NewHttpResolveClient(APIConfig{APIKey: "test-key"})
	client.TelemetryUploader = uploader

	total := 30000
	for i := 0; i < total; i++ {
		client.appendTrace(time.Now(), ProtoLibraryTraces_ProtoTrace_ProtoRequestTrace_PROTO_STATUS_SUCCESS)
	}
	client.Close()

	assert.Greater(t, len(uploader.batches), 1)
	count := 0
	for _, batch := range uploader.batches {
		count += len(batch)
		monitoringJSON, err := telemetryJSON.Marshal(newMonitoring(batch))
		assert.NoError(t, err)
		body, _ := json.Marshal(telemetryUploadRequest{ClientSecret: "test-key", Monitoring: monitoringJSON})
		assert.LessOrEqual(t, len(body), telemetryMaxBytes)
	}
	assert.Equal(t, total, count, "no traces dropped below the cap")
}

func TestHttpResolveClient_Telemetry_NetworkError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("webserver doesn't support hijacking")
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
	}))
	defer server.Close()

	config := APIConfig{
		APIKey:            "test-key",
		APIResolveBaseUrl: server.URL,
		ResolveTimeout:    10 * time.Second,
	}
	client := NewHttpResolveClient(config)

	request := ResolveRequest{
		ClientSecret:      "test-secret",
		EvaluationContext: map[string]interface{}{"targeting_key": "user1"},
		Flags:             []string{"test-flag"},
		Sdk:               sdk{SDK_ID, SDK_VERSION},
	}

	_, err := client.SendResolveRequest(context.Background(), request)
	assert.Error(t, err)

	traces := client.PullTraces()
	assert.Equal(t, 1, len(traces))
	assert.Equal(t, ProtoLibraryTraces_ProtoTrace_ProtoRequestTrace_PROTO_STATUS_ERROR, traces[0].GetRequestTrace().Status)
}

func TestHttpResolveClient_Telemetry_MixedStatuses(t *testing.T) {
	var receivedHeaders []string
	successCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if header := r.Header.Get("X-CONFIDENCE-TELEMETRY"); header != "" {
			receivedHeaders = append(receivedHeaders, header)
		}
		time.Sleep(10 * time.Millisecond)

		if successCount%2 == 0 {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
		}
		successCount++
		json.NewEncoder(w).Encode(ResolveResponse{})
	}))
	defer server.Close()

	config := APIConfig{
		APIKey:            "test-key",
		APIResolveBaseUrl: server.URL,
		ResolveTimeout:    10 * time.Second,
	}
	client := NewHttpResolveClient(config)

	request := ResolveRequest{
		ClientSecret:      "test-secret",
		EvaluationContext: map[string]interface{}{"targeting_key": "user1"},
		Flags:             []string{"test-flag"},
		Sdk:               sdk{SDK_ID, SDK_VERSION},
	}

	for i := 0; i < 4; i++ {
		_, err := client.SendResolveRequest(context.Background(), request)
		if i%2 == 0 {
			assert.NoError(t, err)
		} else {
			assert.Error(t, err)
		}

		traces := client.PullTraces()
		assert.Equal(t, 1, len(traces), "Expected 1 trace after request %d", i)
		if i%2 == 0 {
			assert.Equal(t, ProtoLibraryTraces_ProtoTrace_ProtoRequestTrace_PROTO_STATUS_SUCCESS, traces[0].GetRequestTrace().Status, "Expected success status at index %d", i)
		} else {
			assert.Equal(t, ProtoLibraryTraces_ProtoTrace_ProtoRequestTrace_PROTO_STATUS_ERROR, traces[0].GetRequestTrace().Status, "Expected error status at index %d", i)
		}
	}
}

func TestHttpResolveClient_Telemetry_DeserializationError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(10 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("{"))
	}))
	defer server.Close()

	config := APIConfig{
		APIKey:            "test-key",
		APIResolveBaseUrl: server.URL,
		ResolveTimeout:    10 * time.Second,
	}
	client := NewHttpResolveClient(config)

	request := ResolveRequest{
		ClientSecret:      "test-secret",
		EvaluationContext: map[string]interface{}{"targeting_key": "user1"},
		Flags:             []string{"test-flag"},
		Sdk:               sdk{SDK_ID, SDK_VERSION},
	}

	_, err := client.SendResolveRequest(context.Background(), request)
	assert.Error(t, err)

	traces := client.PullTraces()
	assert.Equal(t, 1, len(traces))
	assert.Equal(t, ProtoLibraryTraces_ProtoTrace_ProtoRequestTrace_PROTO_STATUS_ERROR, traces[0].GetRequestTrace().Status)
}

func TestHttpResolveClient_Telemetry_TimeoutError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate a timeout by sleeping longer than the client's timeout
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(ResolveResponse{})
	}))
	defer server.Close()

	config := APIConfig{
		APIKey:            "test-key",
		APIResolveBaseUrl: server.URL,
		ResolveTimeout:    1 * time.Millisecond, // Set a very short timeout to force timeout
	}
	client := NewHttpResolveClient(config)

	request := ResolveRequest{
		ClientSecret:      "test-secret",
		EvaluationContext: map[string]interface{}{"targeting_key": "user1"},
		Flags:             []string{"test-flag"},
		Sdk:               sdk{SDK_ID, SDK_VERSION},
	}

	_, err := client.SendResolveRequest(context.Background(), request)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "Client.Timeout exceeded while awaiting headers")

	traces := client.PullTraces()
	assert.Equal(t, 1, len(traces))
	assert.Equal(t, ProtoLibraryTraces_PROTO_TRACE_ID_RESOLVE_LATENCY, traces[0].Id)
	assert.NotNil(t, traces[0].GetRequestTrace())
	assert.Equal(t, ProtoLibraryTraces_ProtoTrace_ProtoRequestTrace_PROTO_STATUS_TIMEOUT, traces[0].GetRequestTrace().Status)
	assert.GreaterOrEqual(t, traces[0].GetRequestTrace().MillisecondDuration, uint64(1))
}

func TestHttpResolveClient_Telemetry_Disabled(t *testing.T) {
	uploads := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/telemetry:upload" {
			uploads++
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(ResolveResponse{})
	}))
	defer server.Close()

	client := NewHttpResolveClient(APIConfig{
		APIKey:            "test-key",
		APIResolveBaseUrl: server.URL,
		ResolveTimeout:    10 * time.Second,
		DisableTelemetry:  true,
	})

	_, err := client.SendResolveRequest(context.Background(), testResolveRequest())
	assert.NoError(t, err)
	assert.Equal(t, 0, len(client.PullTraces()))

	client.Close()
	assert.Equal(t, 0, uploads)
}

func testResolveRequest() ResolveRequest {
	return ResolveRequest{
		ClientSecret:      "test-key",
		EvaluationContext: map[string]interface{}{"targeting_key": "user1"},
		Flags:             []string{"test-flag"},
		Sdk:               sdk{SDK_ID, SDK_VERSION},
	}
}
