package docker

import (
	"context"
	"encoding/json"
	"io"

	"github.com/moby/moby/client"
)

// ImageArchive is separate from Engine so callers must explicitly require it.
type ImageArchive interface {
	SaveImage(context.Context, string) (io.ReadCloser, error)
	LoadImage(context.Context, io.Reader) error
}

func (c *Client) SaveImage(ctx context.Context, id string) (io.ReadCloser, error) {
	if err := c.check(ctx); err != nil {
		return nil, err
	}
	stream, err := c.sdk.ImageSave(ctx, []string{id})
	if err != nil {
		return nil, ErrUnavailable
	}
	return stream, nil
}
func (c *Client) LoadImage(ctx context.Context, input io.Reader) error {
	if err := c.check(ctx); err != nil {
		return err
	}
	stream, err := c.sdk.ImageLoad(ctx, input, client.ImageLoadWithQuiet(true))
	if err != nil {
		return ErrUnavailable
	}
	defer stream.Close()
	decoder := json.NewDecoder(io.LimitReader(stream, 1<<20))
	for {
		var event struct {
			Error string `json:"error"`
		}
		err = decoder.Decode(&event)
		if err == io.EOF {
			return ctx.Err()
		}
		if err != nil || event.Error != "" {
			return ErrUnavailable
		}
	}
}
