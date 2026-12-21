package api

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/zhaochy1990/stride/internal/storage"
)

const reservedIdempotencyKeyError = "Idempotency-Key uses a reserved prefix"

func reservedPipelineIdempotencyKey(key string) bool {
	key = idempotencyKeyForPrefixComparison(key)
	return strings.HasPrefix(key, storage.OnboardingInitialPipeline+":") || strings.HasPrefix(key, "pipeline-child:")
}

func reservedJobIdempotencyKey(key string) bool {
	key = idempotencyKeyForPrefixComparison(key)
	return strings.HasPrefix(key, "pipeline:")
}

func reservedPlanSystemIdempotencyKey(key string) bool {
	key = idempotencyKeyForPrefixComparison(key)
	return strings.HasPrefix(key, "rolling:") || strings.HasPrefix(key, "adjust:") || strings.HasPrefix(key, "maintenance:")
}

func idempotencyKeyForPrefixComparison(key string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsMark(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return unicode.ToLower(r)
	}, norm.NFKD.String(key))
}
