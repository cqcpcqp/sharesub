package openai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

type jsonImagesRequest struct {
	Model             string `json:"model"`
	Prompt            string `json:"prompt"`
	Stream            *bool  `json:"stream"`
	N                 *int   `json:"n"`
	Size              string `json:"size"`
	ResponseFormat    string `json:"response_format"`
	Quality           string `json:"quality"`
	Background        string `json:"background"`
	OutputFormat      string `json:"output_format"`
	Moderation        string `json:"moderation"`
	Style             string `json:"style"`
	OutputCompression *int   `json:"output_compression"`
	PartialImages     *int   `json:"partial_images"`
	Complexity        string `json:"complexity"`
	InputFidelity     string `json:"input_fidelity"`
	FrameCount        *int   `json:"frame_count"`
	FrameDurationMS   *int   `json:"frame_duration_ms"`

	SVG    *imageSVGOptions `json:"svg"`
	Images []imageInputURL  `json:"images"`
	Image  imageInputs      `json:"image"`
	Mask   *imageInputURL   `json:"mask"`
	Markup *imageReference  `json:"markup"`
}

type imageReference struct {
	ImageURL string          `json:"image_url"`
	URL      string          `json:"url"`
	FileID   json.RawMessage `json:"file_id"`
}

func (ref imageReference) value() (string, error) {
	if ref.FileID != nil {
		return "", fmt.Errorf("file_id is not supported, use image_url")
	}
	if url := strings.TrimSpace(ref.ImageURL); url != "" {
		return url, nil
	}
	if url := strings.TrimSpace(ref.URL); url != "" {
		return url, nil
	}
	return "", fmt.Errorf("image_url is required")
}

// Clients may supply a URL directly or as an image_url / url object.
type imageInputURL string

func (u *imageInputURL) UnmarshalJSON(data []byte) error {
	var ref imageReference
	if data[0] == '"' {
		if err := json.Unmarshal(data, &ref.ImageURL); err != nil {
			return err
		}
	} else if err := json.Unmarshal(data, &ref); err != nil {
		return err
	}
	url, err := ref.value()
	*u = imageInputURL(url)
	return err
}

// The singular image field accepts one image or a list.
type imageInputs []imageInputURL

func (images *imageInputs) UnmarshalJSON(data []byte) error {
	if data[0] == '[' || bytes.Equal(data, []byte("null")) {
		return json.Unmarshal(data, (*[]imageInputURL)(images))
	}
	var image imageInputURL
	if err := json.Unmarshal(data, &image); err != nil {
		return err
	}
	*images = imageInputs{image}
	return nil
}

func parseJSONImagesRequest(body []byte, request *ImagesRequest) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	var input jsonImagesRequest
	if err := decoder.Decode(&input); err != nil {
		return fmt.Errorf("parse images request: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("images request must contain one JSON object")
	}
	request.Model = strings.TrimSpace(input.Model)
	request.Prompt = strings.TrimSpace(input.Prompt)
	if input.Stream != nil {
		request.Stream = *input.Stream
	}
	if input.N != nil {
		if *input.N <= 0 {
			return fmt.Errorf("n must be greater than 0")
		}
		request.N = *input.N
	}
	request.Size = strings.TrimSpace(input.Size)
	request.ResponseFormat = strings.ToLower(strings.TrimSpace(input.ResponseFormat))
	request.Quality = strings.TrimSpace(input.Quality)
	request.Background = strings.TrimSpace(input.Background)
	request.OutputFormat = strings.TrimSpace(input.OutputFormat)
	request.Moderation = strings.TrimSpace(input.Moderation)
	request.Style = strings.TrimSpace(input.Style)
	request.Compression = input.OutputCompression
	request.PartialImages = input.PartialImages
	request.Complexity = strings.TrimSpace(input.Complexity)
	request.InputFidelity = strings.TrimSpace(input.InputFidelity)
	request.FrameCount = input.FrameCount
	request.FrameDurationMS = input.FrameDurationMS
	request.SVG = input.SVG
	for _, images := range [][]imageInputURL{input.Images, input.Image} {
		if images != nil && len(images) == 0 {
			return fmt.Errorf("image input is required")
		}
		for _, image := range images {
			request.InputImages = append(request.InputImages, string(image))
		}
	}
	if input.Mask != nil {
		request.MaskImage = string(*input.Mask)
	}
	if input.Markup != nil {
		url, err := input.Markup.value()
		if err != nil {
			return fmt.Errorf("markup: %w", err)
		}
		request.MarkupImage = url
	}
	return nil
}
