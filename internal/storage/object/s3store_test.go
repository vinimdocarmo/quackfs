package objectstore

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
)

func TestPutObjectDoesNotOverwriteExistingObject(t *testing.T) {
	var mu sync.Mutex
	var versions []string
	store := newTestS3Store(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/checkpoints/checkpoint-key" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upload: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		mu.Lock()
		defer mu.Unlock()
		if len(versions) != 0 && r.Header.Get("If-None-Match") == "*" {
			w.WriteHeader(http.StatusPreconditionFailed)
			fmt.Fprint(w, "<Error><Code>PreconditionFailed</Code></Error>")
			return
		}
		versions = append(versions, string(data))
	})

	ctx := context.Background()
	require.NoError(t, store.PutObject(ctx, "checkpoint-key", []byte("first checkpoint")))
	require.NoError(t, store.PutObject(ctx, "checkpoint-key", []byte("first checkpoint")))

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"first checkpoint"}, versions)
}

func TestPutObjectReconcilesRetryWhenBothPutRepliesAreLost(t *testing.T) {
	var mu sync.Mutex
	var versions []string
	var heads int
	store := newTestS3Store(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/checkpoints/checkpoint-key" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read upload: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if len(versions) == 0 || r.Header.Get("If-None-Match") != "*" {
				versions = append(versions, string(data))
			}
			panic(http.ErrAbortHandler) // Drop the reply after applying the write condition.
		case http.MethodHead:
			heads++
			if heads == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if len(versions) == 0 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(versions[0])))
		default:
			t.Errorf("unexpected method: %s", r.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	ctx := context.Background()
	data := []byte("first checkpoint")
	var sendErr *smithyhttp.RequestSendError
	require.ErrorAs(t, store.PutObject(ctx, "checkpoint-key", data), &sendErr)
	require.NoError(t, store.PutObject(ctx, "checkpoint-key", data))

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"first checkpoint"}, versions)
}

func TestPutObjectHandlesS3ErrorResponses(t *testing.T) {
	tests := []struct {
		name       string
		putStatus  int
		putCode    string
		headStatus int
		wantError  bool
	}{
		{"unavailable, object exists", http.StatusServiceUnavailable, "SlowDown", http.StatusOK, false},
		{"unavailable, object absent", http.StatusServiceUnavailable, "SlowDown", http.StatusNotFound, true},
		{"S3 request timeout, object exists", http.StatusBadRequest, "RequestTimeout", http.StatusOK, false},
		{"HTTP request timeout, object exists", http.StatusRequestTimeout, "", http.StatusOK, false},
		{"put denied, object exists", http.StatusForbidden, "AccessDenied", http.StatusOK, false},
		{"put and head denied", http.StatusForbidden, "AccessDenied", http.StatusForbidden, true},
		{"unrelated precondition failure", http.StatusPreconditionFailed, "InvalidRequest", http.StatusNotFound, true},
		{"precondition code with wrong status", http.StatusBadRequest, "PreconditionFailed", http.StatusNotFound, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newTestS3Store(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPut:
					w.WriteHeader(tt.putStatus)
					if tt.putCode != "" {
						fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", tt.putCode)
					}
				case r.Method == http.MethodHead:
					w.WriteHeader(tt.headStatus)
				default:
					t.Errorf("unexpected method: %s", r.Method)
					w.WriteHeader(http.StatusBadRequest)
				}
			})

			err := store.PutObject(context.Background(), "checkpoint-key", []byte("checkpoint"))
			if !tt.wantError {
				require.NoError(t, err)
				return
			}
			var responseErr *smithyhttp.ResponseError
			require.ErrorAs(t, err, &responseErr)
			require.Equal(t, tt.putStatus, responseErr.HTTPStatusCode())
			var apiErr smithy.APIError
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, tt.putCode, apiErr.ErrorCode())
		})
	}
}

func TestGetObjectAllowsSingleByteInclusiveRange(t *testing.T) {
	store := newTestS3Store(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/checkpoints/layers/test" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got, want := r.Header.Get("Range"), "bytes=2-2"; got != want {
			t.Errorf("Range header = %q, want %q", got, want)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Range", "bytes 2-2/3")
		w.Header().Set("Content-Length", "1")
		w.WriteHeader(http.StatusPartialContent)
		if _, err := w.Write([]byte{0xab}); err != nil {
			t.Errorf("write response: %v", err)
		}
	})

	data, err := store.GetObject(context.Background(), "layers/test", [2]uint64{2, 2})
	require.NoError(t, err)
	require.Equal(t, []byte{0xab}, data)
}

func TestPutObjectHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := newTestS3Store(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Errorf("unexpected method: %s", r.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		cancel()
		panic(http.ErrAbortHandler)
	})

	require.ErrorIs(t, store.PutObject(ctx, "checkpoint-key", []byte("checkpoint")), context.Canceled)
}

func newTestS3Store(t *testing.T, handler http.HandlerFunc) *S3Store {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := s3.New(s3.Options{
		Region:       "us-east-1",
		Credentials:  credentials.NewStaticCredentialsProvider("access", "secret", ""),
		BaseEndpoint: aws.String(server.URL),
		UsePathStyle: true,
		Retryer:      aws.NopRetryer{},
	})
	return NewS3(client, "checkpoints")
}
