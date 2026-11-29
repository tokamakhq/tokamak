package model

// ProviderCapabilitiesDefaults holds the default capabilities for each provider kind
type ProviderCapabilitiesDefaults struct {
	ImageInput     ImageInputCapability     `json:"image_input"`
	FileAttachment FileAttachmentCapability `json:"file_attachment"`
}

// defaultCapabilities is the static map of hardcoded provider capabilities
var defaultCapabilities = getHardcodedDefaults()

// GetDefaultCapabilities returns the default capabilities for a provider kind
func GetDefaultCapabilities(kind ProviderKind) ProviderCapabilitiesDefaults {
	if caps, exists := defaultCapabilities[string(kind)]; exists {
		return caps
	}

	// Return empty/unsupported capabilities for unknown providers
	return ProviderCapabilitiesDefaults{
		ImageInput: ImageInputCapability{
			Supported: false,
		},
		FileAttachment: FileAttachmentCapability{
			Supported: false,
		},
	}
}

// getHardcodedDefaults returns hardcoded defaults as a fallback
func getHardcodedDefaults() map[string]ProviderCapabilitiesDefaults {
	return map[string]ProviderCapabilitiesDefaults{
		"openai": {
			ImageInput: ImageInputCapability{
				Supported: true,
				URL:       true,
				Base64:    true,
				Schema:    "messages[].content[].type='image_url'; image_url.url=https:// or data:image/...;base64,...",
			},
			FileAttachment: FileAttachmentCapability{
				Supported:  true,
				URL:        false,
				Base64:     false,
				FileUpload: true,
				Schema:     "messages[].content[].type='input_file'; file_id from Files API upload",
			},
		},
		"azure_openai": {
			ImageInput: ImageInputCapability{
				Supported: true,
				URL:       true,
				Base64:    true,
				Schema:    "identical to OpenAI vision; supports https:// and data:image/...;base64,...",
			},
			FileAttachment: FileAttachmentCapability{
				Supported:  true,
				URL:        false,
				Base64:     false,
				FileUpload: true,
				Schema:     "Files uploaded to Azure resource → reference with file_id",
			},
		},
		"google": {
			ImageInput: ImageInputCapability{
				Supported: true,
				URL:       false,
				Base64:    true,
				Schema:    "messages[].parts[].inline_data={mime_type,data} or file_data={file_uri,mime_type}",
			},
			FileAttachment: FileAttachmentCapability{
				Supported:  true,
				URL:        false,
				Base64:     true,
				FileUpload: true,
				Schema:     "Gemini: inline_data for small files; file_data.file_uri for uploaded files",
			},
		},
		"anthropic": {
			ImageInput: ImageInputCapability{
				Supported: true,
				URL:       true,
				Base64:    true,
				Schema:    "messages[].content[].type='image'; image_url=https:// or data:image/...;base64,... or file_id",
			},
			FileAttachment: FileAttachmentCapability{
				Supported:  true,
				URL:        true,
				Base64:     true,
				FileUpload: true,
				Schema:     "messages[].content[].type='input_file'; supports url, inline base64, or file_id",
			},
		},
		"ollama": {
			ImageInput: ImageInputCapability{
				Supported: true,
				URL:       true,
				Base64:    true,
				Schema:    "local path or data URI; multimodal models like llava accept both",
			},
			FileAttachment: FileAttachmentCapability{
				Supported:  true,
				URL:        true,
				Base64:     true,
				FileUpload: false,
				Schema:     "file={path or base64}; handled locally by Ollama server",
			},
		},
		"custom": {
			ImageInput: ImageInputCapability{
				Supported: false,
			},
			FileAttachment: FileAttachmentCapability{
				Supported: false,
			},
		},
		// Jev evaluates text only: the state is a string, JSON object or array
		// of text values. No image, audio, video or file input (docs.typesafe.ai/models).
		"jev": {
			ImageInput: ImageInputCapability{
				Supported: false,
				Schema:    "not supported; pre-process images into text before sending them as state",
			},
			FileAttachment: FileAttachmentCapability{
				Supported: false,
				Schema:    "not supported; put document text in the state object",
			},
		},
		"ocr": {
			ImageInput: ImageInputCapability{
				Supported: false,
			},
			FileAttachment: FileAttachmentCapability{
				Supported:  true,
				URL:        true,
				Base64:     false,
				FileUpload: true,
				Schema:     "Docling OCR supports file upload (/v1/convert/file) or URL source (/v1/convert/source)",
			},
		},
	}
}
