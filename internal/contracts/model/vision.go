package model

import (
	"context"
	"errors"
)

// ErrVisionUnsupported is returned when a model cannot accept image input.
// Vision OCR then records the page as skipped instead of retrying.
var ErrVisionUnsupported = errors.New("vision_not_supported")

// VisionCapable is implemented by adapters that can render image parts.
// Absence or false means callers must not send Images.
type VisionCapable interface {
	SupportsVision() bool
}

// ChatterSupportsVision reports whether the adapter can accept image parts.
func ChatterSupportsVision(chatter Chatter) bool {
	capable, ok := chatter.(VisionCapable)
	return ok && capable.SupportsVision()
}

// VisionCapabilityResolver is implemented by routing adapters whose vision
// capability depends on the bound model rather than the deployment default.
type VisionCapabilityResolver interface {
	SupportsVisionModel(ctx context.Context, model string) bool
}

// ChatterSupportsVisionFor resolves vision capability for one request model.
func ChatterSupportsVisionFor(ctx context.Context, chatter Chatter, model string) bool {
	if resolver, ok := chatter.(VisionCapabilityResolver); ok {
		return resolver.SupportsVisionModel(ctx, model)
	}
	return ChatterSupportsVision(chatter)
}
