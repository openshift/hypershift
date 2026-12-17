package util

import (
	"errors"

	"github.com/aws/aws-sdk-go-v2/config"

	utilerrors "k8s.io/apimachinery/pkg/util/errors"
)

// errRegionRequired is returned when no AWS region is available for an STS AssumeRole call.
// It is a configuration error, so retrying the operation cannot succeed.
var errRegionRequired = errors.New("region is required to assume role")

func IsErrorRetryable(err error) bool {
	var aggregate utilerrors.Aggregate
	if errors.As(err, &aggregate) {
		if len(aggregate.Errors()) == 1 {
			err = aggregate.Errors()[0]
		} else {
			// We aggregate all errors, utilerrors.Aggregate does for safety reasons not support
			// errors.As (As it can't know what to do when there are multiple matches), so we
			// iterate and bail out if there are only non-retryable configuration errors
			hasOnlyConfigErrors := true
			for _, err := range aggregate.Errors() {
				if !isNonRetryableConfigError(err) {
					hasOnlyConfigErrors = false
					break
				}
			}
			if hasOnlyConfigErrors {
				return false
			}
			// errors.Is on an aggregate matches if any member matches, so only the credential
			// load check applies to the error as a whole.
			return !isCredentialLoadError(err)
		}
	}

	return !isNonRetryableConfigError(err)
}

// isNonRetryableConfigError reports whether err is an AWS configuration error that retrying cannot fix:
// a shared config load error or a missing region for an STS AssumeRole call.
func isNonRetryableConfigError(err error) bool {
	return isCredentialLoadError(err) || errors.Is(err, errRegionRequired)
}

func isCredentialLoadError(err error) bool {
	var sharedCfgErr config.SharedConfigLoadError
	return errors.As(err, &sharedCfgErr)
}
