package confidence

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

type HttpResolveClient struct {
	Client            *http.Client
	Config            APIConfig
	TelemetryUploader TelemetryUploader

	mu             sync.Mutex
	traces         []*ProtoLibraryTraces_ProtoTrace
	traceSizes     []int
	bufferedBytes  int
	envelopeBytes  int
	pendingUploads sync.WaitGroup
}

func NewHttpResolveClient(config APIConfig) *HttpResolveClient {
	return &HttpResolveClient{
		Client: &http.Client{
			Timeout: config.ResolveTimeout,
		},
		Config:            config,
		TelemetryUploader: NewHttpTelemetryUploader(config, &noopLogger{}),
		envelopeBytes:     telemetryEnvelopeBytes(config.APIKey),
	}
}

// PullTraces removes and returns all buffered traces.
func (client *HttpResolveClient) PullTraces() []*ProtoLibraryTraces_ProtoTrace {
	client.mu.Lock()
	defer client.mu.Unlock()
	return client.drainLocked()
}

func (client *HttpResolveClient) drainLocked() []*ProtoLibraryTraces_ProtoTrace {
	traces := client.traces
	client.traces = nil
	client.traceSizes = nil
	client.bufferedBytes = 0
	if traces == nil {
		return []*ProtoLibraryTraces_ProtoTrace{}
	}
	return traces
}

func (client *HttpResolveClient) uploadAsync(traces []*ProtoLibraryTraces_ProtoTrace) {
	if len(traces) == 0 {
		return
	}
	client.pendingUploads.Add(1)
	go func() {
		defer client.pendingUploads.Done()
		client.TelemetryUploader.upload(context.Background(), newMonitoring(traces))
	}()
}

// Close uploads any buffered telemetry and waits for in-flight uploads.
func (client *HttpResolveClient) Close() {
	client.uploadAsync(client.PullTraces())
	client.pendingUploads.Wait()
}

func parseErrorMessage(body io.ReadCloser) string {
	var resolveError resolveErrorMessage
	decoder := json.NewDecoder(body)
	decoder.UseNumber()
	err := decoder.Decode(&resolveError)
	if err != nil {
		return ""
	}
	return resolveError.Message
}

func (client *HttpResolveClient) appendTrace(startTime time.Time, status ProtoLibraryTraces_ProtoTrace_ProtoRequestTrace_ProtoStatus) {
	if client.Config.DisableTelemetry {
		return
	}
	trace := &ProtoLibraryTraces_ProtoTrace{
		Id: ProtoLibraryTraces_PROTO_TRACE_ID_RESOLVE_LATENCY,
		Trace: &ProtoLibraryTraces_ProtoTrace_RequestTrace{
			RequestTrace: &ProtoLibraryTraces_ProtoTrace_ProtoRequestTrace{
				MillisecondDuration: uint64(time.Since(startTime).Milliseconds()),
				Status:              status,
			},
		},
	}
	size := traceJSONBytes(trace)

	client.mu.Lock()
	defer client.mu.Unlock()
	// Flush before the trace that would cross the cap, so a batch overshoots by at most one trace.
	if len(client.traces) > 0 && client.envelopeBytes+client.bufferedBytes+size > telemetryMaxBytes {
		client.uploadAsync(client.drainLocked())
	}
	client.traces = append(client.traces, trace)
	client.traceSizes = append(client.traceSizes, size)
	client.bufferedBytes += size
	// Drop oldest if still over the cap.
	for len(client.traces) > 1 && client.envelopeBytes+client.bufferedBytes > telemetryMaxBytes {
		client.bufferedBytes -= client.traceSizes[0]
		client.traces = client.traces[1:]
		client.traceSizes = client.traceSizes[1:]
	}
}

func (client *HttpResolveClient) SendResolveRequest(ctx context.Context,
	request ResolveRequest) (ResolveResponse, error) {
	jsonRequest, err := json.Marshal(request)
	if err != nil {
		return ResolveResponse{}, fmt.Errorf("error when serializing request to the resolver service: %w", err)
	}

	payload := bytes.NewBuffer(jsonRequest)
	req, err := http.NewRequestWithContext(ctx,
		http.MethodPost, fmt.Sprintf("%s/v1/flags:resolve", client.Config.APIResolveBaseUrl), payload)
	if err != nil {
		return ResolveResponse{}, err
	}

	startTime := time.Now()
	resp, err := client.Client.Do(req)
	if err != nil {
		status := ProtoLibraryTraces_ProtoTrace_ProtoRequestTrace_PROTO_STATUS_ERROR
		if err, ok := err.(interface{ Timeout() bool }); ok && err.Timeout() {
			status = ProtoLibraryTraces_ProtoTrace_ProtoRequestTrace_PROTO_STATUS_TIMEOUT
		}
		client.appendTrace(startTime, status)
		return ResolveResponse{}, fmt.Errorf("error when calling the resolver service: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		client.appendTrace(startTime, ProtoLibraryTraces_ProtoTrace_ProtoRequestTrace_PROTO_STATUS_ERROR)
		return ResolveResponse{},
			fmt.Errorf("got '%s' error from the resolver service: %s", resp.Status, parseErrorMessage(resp.Body))
	}

	var result ResolveResponse
	decoder := json.NewDecoder(resp.Body)
	decoder.UseNumber()
	err = decoder.Decode(&result)
	if err != nil {
		client.appendTrace(startTime, ProtoLibraryTraces_ProtoTrace_ProtoRequestTrace_PROTO_STATUS_ERROR)
		return ResolveResponse{}, fmt.Errorf("error when deserializing response from the resolver service: %w", err)
	}

	client.appendTrace(startTime, ProtoLibraryTraces_ProtoTrace_ProtoRequestTrace_PROTO_STATUS_SUCCESS)
	return result, nil
}
