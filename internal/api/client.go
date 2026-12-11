package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"uniondeploy/internal/wire"
)

func EncodeRequest(req Request) ([]byte, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := DecodeRequest(bytes.NewReader(b)); err != nil {
		return nil, err
	}
	return b, nil
}

func DecodeResponse(reader io.Reader, request Request) (Response, error) {
	var response Response
	b, err := wire.Read(reader)
	if err != nil {
		return response, errors.New("invalid RPC response")
	}
	if err := wire.DecodeJSON(b, &response); err != nil {
		return response, errors.New("invalid RPC response")
	}
	hasResult := len(response.Result) != 0 && !bytes.Equal(response.Result, []byte("null"))
	if response.APIVersion != Version || response.RequestID != request.RequestID || hasResult == (response.Error != nil) {
		return Response{}, errors.New("invalid RPC response envelope")
	}
	if response.Error != nil {
		message, ok := messages[response.Error.Code]
		if !ok {
			return Response{}, errors.New("unknown RPC error code")
		}
		// Never forward arbitrary remote error text to the terminal.
		response.Error.Message = message
	}
	return response, nil
}

func Call(ctx context.Context, socket string, request Request) (Response, error) {
	b, err := EncodeRequest(request)
	if err != nil {
		return Response{}, err
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://agent/v1/rpc", bytes.NewReader(b))
	if err != nil {
		return Response{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return Response{}, errors.New("cannot complete agent request; apply outcome may be unknown")
	}
	defer resp.Body.Close()
	result, err := DecodeResponse(resp.Body, request)
	if err != nil {
		return Response{}, err
	}
	if (resp.StatusCode >= 200 && resp.StatusCode < 300) != (result.Error == nil) {
		return Response{}, errors.New("inconsistent RPC response status")
	}
	return result, nil
}
