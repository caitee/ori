package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"

	"ori/internal/llm"
)

// ChainTransforms composes multiple TransformContext into one. They run in
// order and each sees the output of the previous.
func ChainTransforms(fns ...TransformContext) TransformContext {
	fns = append([]TransformContext(nil), fns...)
	return func(ctx context.Context, msgs []AgentMessage) ([]AgentMessage, error) {
		var err error
		for _, f := range fns {
			if f == nil {
				continue
			}
			msgs, err = f(ctx, msgs)
			if err != nil {
				return nil, err
			}
		}
		return msgs, nil
	}
}

// DetectImageMIME returns the image/* MIME type implied by the first bytes of
// data, or "" if unrecognized. Kept here because channels / attachments use
// it to feed images into llm.ImageContent.
func DetectImageMIME(data []byte) string {
	if len(data) < 12 {
		return ""
	}
	if bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return "image/png"
	}
	if bytes.HasPrefix(data, []byte("\xff\xd8\xff")) {
		return "image/jpeg"
	}
	if bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")) {
		return "image/gif"
	}
	if bytes.HasPrefix(data, []byte("RIFF")) && bytes.HasPrefix(data[8:12], []byte("WEBP")) {
		return "image/webp"
	}
	return ""
}

// EncodeImageBase64 reads an image file and returns an llm.ImageContent block,
// or an error if the file cannot be read or is not a recognized image format.
func EncodeImageBase64(path string) (llm.ImageContent, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return llm.ImageContent{}, err
	}
	mime := DetectImageMIME(data)
	if mime == "" {
		return llm.ImageContent{}, fmt.Errorf("unsupported image: %s", path)
	}
	return llm.ImageContent{
		Data:     base64.StdEncoding.EncodeToString(data),
		MimeType: mime,
	}, nil
}
