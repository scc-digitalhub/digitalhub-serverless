package extproc

import (
	"context"
	"net"
	"testing"
	"time"

	epb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

// Mock RequestProcessor implementation
type MockRequestProcessor struct {
	mock.Mock
}

func (m *MockRequestProcessor) GetName() string {
	args := m.Called()
	return args.String(0)
}

func (m *MockRequestProcessor) GetOptions() *ProcessingOptions {
	args := m.Called()
	return args.Get(0).(*ProcessingOptions)
}

func (m *MockRequestProcessor) ProcessRequestHeaders(ctx *RequestContext, headers AllHeaders) error {
	args := m.Called(ctx, headers)
	return args.Error(0)
}

func (m *MockRequestProcessor) ProcessRequestTrailers(ctx *RequestContext, trailers AllHeaders) error {
	args := m.Called(ctx, trailers)
	return args.Error(0)
}

func (m *MockRequestProcessor) ProcessResponseHeaders(ctx *RequestContext, headers AllHeaders) error {
	args := m.Called(ctx, headers)
	return args.Error(0)
}

func (m *MockRequestProcessor) ProcessResponseTrailers(ctx *RequestContext, trailers AllHeaders) error {
	args := m.Called(ctx, trailers)
	return args.Error(0)
}

func (m *MockRequestProcessor) ProcessRequestBody(ctx *RequestContext, body []byte) error {
	args := m.Called(ctx, body)
	return args.Error(0)
}

func (m *MockRequestProcessor) ProcessResponseBody(ctx *RequestContext, body []byte) error {
	args := m.Called(ctx, body)
	return args.Error(0)
}

func TestDefaultServerOptions(t *testing.T) {
	opts := DefaultServerOptions()
	assert.Equal(t, 15, opts.GracefulShutdownTimeout)
	assert.Equal(t, uint32(100), opts.MaxConcurrentStreams)
}

func TestGenericExtProcServer(t *testing.T) {
	mockProcessor := new(MockRequestProcessor)
	mockProcessor.On("GetName").Return("test-processor")
	defaultOpts := NewDefaultOptions()
	mockProcessor.On("GetOptions").Return(defaultOpts)
	mockProcessor.On("ProcessRequestHeaders", mock.Anything, mock.Anything).Return(nil)
	mockProcessor.On("ProcessResponseHeaders", mock.Anything, mock.Anything).Return(nil)
	mockProcessor.On("ProcessRequestBody", mock.Anything, mock.Anything).Return(nil)
	mockProcessor.On("ProcessResponseBody", mock.Anything, mock.Anything).Return(nil)
	mockProcessor.On("ProcessRequestTrailers", mock.Anything, mock.Anything).Return(nil)
	mockProcessor.On("ProcessResponseTrailers", mock.Anything, mock.Anything).Return(nil)

	name := mockProcessor.GetName()
	opts := mockProcessor.GetOptions()
	server := &GenericExtProcServer{
		name:      name,
		processor: mockProcessor,
		options:   opts,
	}

	// Create a buffer for testing gRPC
	listener := bufconn.Listen(1024 * 1024)
	s := grpc.NewServer()
	epb.RegisterExternalProcessorServer(s, server)

	go func() {
		if err := s.Serve(listener); err != nil {
			t.Error(err)
		}
	}()

	// Create a client connection
	ctx := context.Background()
	conn, err := grpc.DialContext(ctx, "", grpc.WithContextDialer(
		func(context.Context, string) (net.Conn, error) {
			return listener.Dial()
		}),
		grpc.WithInsecure(),
	)
	require.NoError(t, err)
	defer conn.Close()

	client := epb.NewExternalProcessorClient(conn)
	stream, err := client.Process(ctx)
	require.NoError(t, err)

	// Test stream processing by sending various types of requests
	// Send request headers
	err = stream.Send(&epb.ProcessingRequest{
		Request: &epb.ProcessingRequest_RequestHeaders{},
	})
	require.NoError(t, err)

	// Send request body
	err = stream.Send(&epb.ProcessingRequest{
		Request: &epb.ProcessingRequest_RequestBody{},
	})
	require.NoError(t, err)

	// Send request trailers
	err = stream.Send(&epb.ProcessingRequest{
		Request: &epb.ProcessingRequest_RequestTrailers{},
	})
	require.NoError(t, err)

	// Send response headers
	err = stream.Send(&epb.ProcessingRequest{
		Request: &epb.ProcessingRequest_ResponseHeaders{},
	})
	require.NoError(t, err)

	// Send response body
	err = stream.Send(&epb.ProcessingRequest{
		Request: &epb.ProcessingRequest_ResponseBody{},
	})
	require.NoError(t, err)

	// Send response trailers
	err = stream.Send(&epb.ProcessingRequest{
		Request: &epb.ProcessingRequest_ResponseTrailers{},
	})
	require.NoError(t, err)

	// Wait a bit for the server to process all requests
	time.Sleep(100 * time.Millisecond)

	// Cleanup
	stream.CloseSend()
	s.GracefulStop()
	mockProcessor.AssertExpectations(t)
}

func TestServerStartAndShutdown(t *testing.T) {
	mockProcessor := new(MockRequestProcessor)
	mockProcessor.On("GetName").Return("test-processor")
	mockProcessor.On("GetOptions").Return(NewDefaultOptions())

	server, err := NewServer(ExtProcServerOptions{GracefulShutdownTimeout: 1, MaxConcurrentStreams: 10}, mockProcessor)
	require.NoError(t, err)
	require.NoError(t, server.Start(0)) // a free port
	require.NotEmpty(t, server.Addr())

	conn, err := net.DialTimeout("tcp", server.Addr(), time.Second)
	require.NoError(t, err)
	conn.Close()

	begin := time.Now()
	server.Shutdown(context.Background())
	require.Less(t, time.Since(begin), 3*time.Second)
	// asked of the listener itself: another test may take the port the moment
	// it is free, and a connection to it would say nothing
	_, err = server.listener.Accept()
	require.ErrorIs(t, err, net.ErrClosed, "the port must be closed after Shutdown")
	mockProcessor.AssertExpectations(t)
}

func TestServerNeedsAProcessor(t *testing.T) {
	_, err := NewServer(DefaultServerOptions(), nil)
	require.Error(t, err)
}
