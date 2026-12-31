package client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	v1alpha2 "github.com/tektoncd/results/proto/v1alpha2/results_go_proto"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/transport"
)

const (
	listResultsPath   = "/apis/results.tekton.dev/v1alpha2/parents/%s/results"
	getResultsPath    = "/apis/results.tekton.dev/v1alpha2/parents/%s"
	deleteResultsPath = "/apis/results.tekton.dev/v1alpha2/parents/%s"
	listRecordsPath   = "/apis/results.tekton.dev/v1alpha2/parents/%s/records"
	getRecordPath     = "/apis/results.tekton.dev/v1alpha2/parents/%s"
	deleteRecordPath  = "/apis/results.tekton.dev/v1alpha2/parents/%s"
)

// RESTClient represents rest API client to connect to Tekton results api server.
type RESTClient interface {
	CloseIdleConnections()
	GetResult(ctx context.Context, in *v1alpha2.GetResultRequest) (*v1alpha2.Result, error)
	ListResults(ctx context.Context, in *v1alpha2.ListResultsRequest) (*v1alpha2.ListResultsResponse, error)
	DeleteResult(ctx context.Context, in *v1alpha2.DeleteResultRequest) (*emptypb.Empty, error)
	GetRecord(ctx context.Context, in *v1alpha2.GetRecordRequest) (*v1alpha2.Record, error)
	ListRecords(ctx context.Context, in *v1alpha2.ListRecordsRequest) (*v1alpha2.ListRecordsResponse, error)
	DeleteRecord(ctx context.Context, in *v1alpha2.DeleteRecordRequest) (*emptypb.Empty, error)
}

type restClient struct {
	httpClient *http.Client
	url        *url.URL
}

// HTTPError preserves the response status returned by the REST API.
type HTTPError struct {
	StatusCode int
	Status     string
}

func (e *HTTPError) Error() string {
	if e.Status != "" {
		return e.Status
	}
	return http.StatusText(e.StatusCode)
}

// NewRESTClient creates a new REST client.
func NewRESTClient(serverAddress string, opts ...RestOption) (RESTClient, error) {
	u, err := url.Parse(serverAddress)
	if err != nil {
		return nil, err
	}
	rc := &restClient{
		httpClient: &http.Client{},
		url:        u,
	}
	for _, option := range opts {
		err := option(rc)
		if err != nil {
			return nil, err
		}
	}

	return rc, nil
}

// CloseIdleConnections releases idle HTTP connections, including those behind
// Kubernetes transport wrappers. It does not interrupt active requests.
func (c *restClient) CloseIdleConnections() {
	rt := c.httpClient.Transport
	if rt == nil {
		rt = http.DefaultTransport
	}
	utilnet.CloseIdleConnectionsFor(rt)
}

// RestOption is customization of the HTTP Client.
type RestOption func(client *restClient) error

// WithConfig allows customization of the HTTP Client.
func WithConfig(config *transport.Config) RestOption {
	return func(c *restClient) error {
		tc, err := transport.New(config)
		if err != nil {
			return err
		}
		c.httpClient.Transport = tc
		return nil
	}
}

// WithTimeout adds universal timeout for all HTTP request.
func WithTimeout(duration time.Duration) RestOption {
	return func(c *restClient) error {
		c.httpClient.Timeout = duration * time.Second
		return nil
	}
}

// TODO: Get these methods from a generated client

// GetResult makes request to get result
func (c *restClient) GetResult(ctx context.Context, in *v1alpha2.GetResultRequest) (*v1alpha2.Result, error) {
	out := &v1alpha2.Result{}
	return out, c.send(ctx, http.MethodGet, fmt.Sprintf(getResultsPath, in.Name), nil, out)
}

// ListResults makes request and get result list
func (c *restClient) ListResults(ctx context.Context, in *v1alpha2.ListResultsRequest) (*v1alpha2.ListResultsResponse, error) {
	out := &v1alpha2.ListResultsResponse{}
	return out, c.send(ctx, http.MethodGet, fmt.Sprintf(listResultsPath, in.Parent), in, out)
}

// DeleteResult makes request to delete result
func (c *restClient) DeleteResult(ctx context.Context, in *v1alpha2.DeleteResultRequest) (*emptypb.Empty, error) {
	out := &emptypb.Empty{}
	return &emptypb.Empty{}, c.send(ctx, http.MethodDelete, fmt.Sprintf(deleteResultsPath, in.Name), nil, out)
}

// GetRecord makes request to get record
func (c *restClient) GetRecord(ctx context.Context, in *v1alpha2.GetRecordRequest) (*v1alpha2.Record, error) {
	out := &v1alpha2.Record{}
	return out, c.send(ctx, http.MethodGet, fmt.Sprintf(getRecordPath, in.Name), nil, out)
}

// ListRecords makes request to get record list
func (c *restClient) ListRecords(ctx context.Context, in *v1alpha2.ListRecordsRequest) (*v1alpha2.ListRecordsResponse, error) {
	out := &v1alpha2.ListRecordsResponse{}
	return out, c.send(ctx, http.MethodGet, fmt.Sprintf(listRecordsPath, in.Parent), in, out)
}

// DeleteRecord makes request to delete record
func (c *restClient) DeleteRecord(ctx context.Context, in *v1alpha2.DeleteRecordRequest) (*emptypb.Empty, error) {
	out := &emptypb.Empty{}
	return &emptypb.Empty{}, c.send(ctx, http.MethodDelete, fmt.Sprintf(deleteRecordPath, in.Name), nil, out)
}

type listRequest interface {
	GetFilter() string
	GetOrderBy() string
	GetPageSize() int32
	GetPageToken() string
}

func (c *restClient) send(ctx context.Context, method, path string, list listRequest, out proto.Message) error {
	u := c.url.JoinPath(path)
	if list != nil {
		query := u.Query()
		if filter := list.GetFilter(); filter != "" {
			query.Set("filter", filter)
		}
		if order := list.GetOrderBy(); order != "" {
			query.Set("order_by", order)
		}
		if size := list.GetPageSize(); size != 0 {
			query.Set("page_size", strconv.FormatInt(int64(size), 10))
		}
		if token := list.GetPageToken(); token != "" {
			query.Set("page_token", token)
		}
		u.RawQuery = query.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return err
	}

	res, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_ = res.Body.Close()
	}()

	if res.StatusCode != http.StatusOK {
		return &HTTPError{
			StatusCode: res.StatusCode,
			Status:     http.StatusText(res.StatusCode),
		}
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}

	return protojson.Unmarshal(b, out)
}
