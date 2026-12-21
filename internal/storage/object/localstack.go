package objectstore

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// NewLocalStack builds the LocalStack-backed S3 object store shared by the
// quackfs process, the test suite, and any other LocalStack consumer. The
// endpoint, region, and bucket identify the LocalStack instance to talk to;
// the credentials are always LocalStack's static test credentials.
func NewLocalStack(endpoint, region, bucket string) (*S3Store, error) {
	cfg, err := config.LoadDefaultConfig(context.Background(),
		config.WithRegion(region),
		// Use static credentials for LocalStack
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			"test", "test", "test")),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to configure AWS client: %w", err)
	}

	// Create an S3 client with custom endpoint for LocalStack
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = true // Required for LocalStack
		o.DisableLogOutputChecksumValidationSkipped = true
	})

	return NewS3(client, bucket), nil
}
