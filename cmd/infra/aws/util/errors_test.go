package util

import (
	"errors"
	"fmt"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/aws/aws-sdk-go-v2/config"

	utilerrors "k8s.io/apimachinery/pkg/util/errors"
)

func TestIsErrorRetryable(t *testing.T) {
	t.Parallel()
	regionRequiredErr := fmt.Errorf("%w: no region was provided", errRegionRequired)
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "When error is a generic error, it should be retryable",
			err:      errors.New("some transient error"),
			expected: true,
		},
		{
			name:     "When error is a credential load error, it should not be retryable",
			err:      config.SharedConfigLoadError{},
			expected: false,
		},
		{
			name:     "When error is a wrapped credential load error, it should not be retryable",
			err:      fmt.Errorf("loading config: %w", config.SharedConfigLoadError{}),
			expected: false,
		},
		{
			name:     "When aggregate has single generic error, it should be retryable",
			err:      utilerrors.NewAggregate([]error{errors.New("transient")}),
			expected: true,
		},
		{
			name:     "When aggregate has single credential load error, it should not be retryable",
			err:      utilerrors.NewAggregate([]error{config.SharedConfigLoadError{}}),
			expected: false,
		},
		{
			name: "When aggregate has only credential load errors, it should not be retryable",
			err: utilerrors.NewAggregate([]error{
				config.SharedConfigLoadError{},
				config.SharedConfigLoadError{},
			}),
			expected: false,
		},
		{
			name: "When aggregate has mixed errors, it should be retryable",
			err: utilerrors.NewAggregate([]error{
				config.SharedConfigLoadError{},
				errors.New("some other error"),
			}),
			expected: true,
		},
		{
			name:     "When wrapped aggregate has single generic error, it should be retryable",
			err:      fmt.Errorf("operation failed: %w", utilerrors.NewAggregate([]error{errors.New("transient")})),
			expected: true,
		},
		{
			name: "When credential load error wraps an aggregate with other errors, it should not be retryable",
			err: config.SharedConfigLoadError{Err: utilerrors.NewAggregate([]error{
				errors.New("first error"),
				errors.New("second error"),
			})},
			expected: false,
		},
		{
			name:     "When error wraps the region required error, it should not be retryable",
			err:      regionRequiredErr,
			expected: false,
		},
		{
			name:     "When aggregate has single region required error, it should not be retryable",
			err:      utilerrors.NewAggregate([]error{regionRequiredErr}),
			expected: false,
		},
		{
			name: "When aggregate has only credential load and region required errors, it should not be retryable",
			err: utilerrors.NewAggregate([]error{
				config.SharedConfigLoadError{},
				regionRequiredErr,
			}),
			expected: false,
		},
		{
			name: "When aggregate has region required and other errors, it should be retryable",
			err: utilerrors.NewAggregate([]error{
				regionRequiredErr,
				errors.New("some other error"),
			}),
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(IsErrorRetryable(tt.err)).To(Equal(tt.expected))
		})
	}
}
