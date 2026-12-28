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
	Images            []struct {
		ImageURL string `json:"image_url"`
	} `json:"images"`
	Mask *struct {
		ImageURL string `json:"image_url"`
	} `json:"mask"`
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
	for _, image := range input.Images {
		if imageURL := strings.TrimSpace(image.ImageURL); imageURL != "" {
			request.InputImages = append(request.InputImages, imageURL)
		}
	}
	if input.Mask != nil {
		request.MaskImage = strings.TrimSpace(input.Mask.ImageURL)
	}
	return nil
}
