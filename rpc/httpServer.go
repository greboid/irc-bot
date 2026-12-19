package rpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	grpcauth "github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/auth"
	grpcmetadata "github.com/grpc-ecosystem/go-grpc-middleware/v2/metadata"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type httpServer struct {
	WebPort int
	plugins []Plugin
	pathMu  sync.RWMutex
	pathMap map[string]*descriptor
}

func (h *httpServer) mustEmbedUnimplementedHTTPPluginServer() {
}

type descriptor struct {
	prefix  string
	stream  *HTTPPlugin_GetRequestServer
	receive chan *HttpResponse
}

func NewHttpServer(port int, plugin []Plugin) *httpServer {
	return &httpServer{
		WebPort: port,
		plugins: plugin,
		pathMap: make(map[string]*descriptor),
	}

}

func (h *httpServer) Start() {
	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("/", h.handleRequest)
		server := http.Server{
			Addr:    fmt.Sprintf(":%d", h.WebPort),
			Handler: mux,
		}
		go func() {
			if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				slog.Error("Error starting HTTP", "error", err)
			}
		}()
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, os.Interrupt, os.Kill)
		<-stop
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			slog.Error("Unable to shutdown", "error", err)
		}
	}()
}

func (h *httpServer) authPlugin(ctx context.Context) (context.Context, error) {
	token, err := grpcauth.AuthFromMD(ctx, "bearer")
	if err != nil {
		return nil, status.Errorf(codes.Unauthenticated, "invalid auth token: %s", err.Error())
	}
	if !h.checkPlugin(token) {
		return nil, status.Errorf(codes.Unauthenticated, "access denied")
	}
	return ctx, nil
}

func (h *httpServer) checkPlugin(token string) bool {
	for _, plugin := range h.plugins {
		if plugin.Token == token {
			return true
		}
	}
	return false
}

func (h *httpServer) handleRequest(writer http.ResponseWriter, request *http.Request) {
	h.pathMu.RLock()
	var desc *descriptor
	for _, d := range h.pathMap {
		if strings.HasPrefix(request.URL.Path, fmt.Sprintf("/%s", d.prefix)) {
			desc = d
			break
		}
	}
	h.pathMu.RUnlock()
	if desc != nil {
		stream := *desc.stream
		if stream != nil {
			rpcHttpc, err := ConvertHTTPToRPC(request)
			if err != nil {
				slog.Error("Unable to read input")
				writer.WriteHeader(http.StatusInternalServerError)
				_, _ = writer.Write([]byte("Unable to read input"))
				return
			}
			err = stream.Send(rpcHttpc)
			if err != nil {
				slog.Error("Unable to send to plugin")
				writer.WriteHeader(http.StatusInternalServerError)
				_, _ = writer.Write([]byte("Unable to send to handler"))
				return
			}
			select {
			case response := <-desc.receive:
				for index := range response.Header {
					writer.Header().Add(response.Header[index].Key, response.Header[index].Value)
				}
				writer.WriteHeader(int(response.Status))
				_, _ = writer.Write(response.Body)
				return
			case <-time.After(5 * time.Second):
				slog.Error("Timeout waiting for plugin", "path", request.URL.Path)
				writer.WriteHeader(http.StatusGatewayTimeout)
				_, _ = writer.Write([]byte("Timeout waiting for handler"))
				return
			}
		}
	}
	writer.WriteHeader(http.StatusNotFound)
	_, _ = writer.Write([]byte("Handler not found"))
}

func (h *httpServer) GetRequest(stream HTTPPlugin_GetRequestServer) error {
	path := grpcmetadata.ExtractIncoming(stream.Context()).Get("path")
	h.pathMu.Lock()
	if _, ok := h.pathMap[path]; ok {
		h.pathMu.Unlock()
		return errors.New("prefix already registered")
	}
	slog.Debug("Plugin listening", "prefix", path)
	descriptor := &descriptor{
		prefix:  path,
		receive: make(chan *HttpResponse, 1),
		stream:  &stream,
	}
	h.pathMap[path] = descriptor
	h.pathMu.Unlock()
	for {
		in, err := stream.Recv()
		if err == io.EOF {
			slog.Debug("Plugin stopped listening", "prefix", path)
			h.pathMu.Lock()
			delete(h.pathMap, path)
			h.pathMu.Unlock()
			return nil
		}
		if err != nil {
			slog.Debug("Plugin stopped listening", "prefix", path)
			h.pathMu.Lock()
			delete(h.pathMap, path)
			h.pathMu.Unlock()
			return err
		}
		descriptor.receive <- in
	}
}

func ConvertHTTPToRPC(r *http.Request) (*HttpRequest, error) {
	body, err := ioutil.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	return &HttpRequest{
		Header: ConvertToRPCHeaders(r.Header),
		Body:   body,
		Path:   r.URL.Path,
		Method: r.Method,
	}, nil
}

func ConvertRPCToHTTP(r *HttpRequest) *http.Request {
	return &http.Request{
		Method: r.Method,
		Header: ConvertFromRPCHeaders(r.Header),
		Body:   io.NopCloser(bytes.NewReader(r.Body)),
	}
}

func ConvertFromRPCHeaders(headers []*HttpHeader) http.Header {
	httpHeaders := http.Header{}
	for index := range headers {
		httpHeaders.Add(headers[index].Key, headers[index].Value)
	}
	return httpHeaders
}

func ConvertToRPCHeaders(headers http.Header) []*HttpHeader {
	rpcHeaders := make([]*HttpHeader, 0)
	for key, value := range headers {
		for index := range value {
			rpcHeaders = append(rpcHeaders, &HttpHeader{
				Key:   key,
				Value: value[index],
			})
		}

	}
	return rpcHeaders
}
