/*
Copyright 2026 The Dapr Authors
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package daprd

import (
	"context"
	"errors"
	"io"
	"testing"

	"google.golang.org/grpc"

	commonv1 "github.com/dapr/dapr/pkg/proto/common/v1"
	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
)

// Encrypt encrypts data with the high-level crypto API over gRPC, and returns
// the whole document or the error of the call.
func (d *Daprd) Encrypt(t *testing.T, ctx context.Context, component, key, alg string, data []byte) ([]byte, error) {
	t.Helper()

	// Cancelling closes the stream when returning early on an error, so daprd can shut down
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := d.GRPCClient(t, ctx).EncryptAlpha1(ctx)
	if err != nil {
		return nil, err
	}
	err = stream.Send(&rtv1.EncryptRequest{
		Options: &rtv1.EncryptRequestOptions{
			ComponentName:    component,
			KeyName:          key,
			KeyWrapAlgorithm: alg,
		},
		Payload: &commonv1.StreamPayload{Data: data},
	})
	if err != nil {
		return nil, err
	}
	return recvCryptoStream[*rtv1.EncryptResponse](stream)
}

// Decrypt decrypts a document with the high-level crypto API over gRPC, and
// returns the whole plaintext or the error of the call.
func (d *Daprd) Decrypt(t *testing.T, ctx context.Context, component, key string, data []byte) ([]byte, error) {
	t.Helper()

	// Cancelling closes the stream when returning early on an error, so daprd can shut down
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := d.GRPCClient(t, ctx).DecryptAlpha1(ctx)
	if err != nil {
		return nil, err
	}
	err = stream.Send(&rtv1.DecryptRequest{
		Options: &rtv1.DecryptRequestOptions{
			ComponentName: component,
			KeyName:       key,
		},
		Payload: &commonv1.StreamPayload{Data: data},
	})
	if err != nil {
		return nil, err
	}
	return recvCryptoStream[*rtv1.DecryptResponse](stream)
}

func recvCryptoStream[T interface {
	GetPayload() *commonv1.StreamPayload
}](stream interface {
	grpc.ClientStream
	Recv() (T, error)
},
) ([]byte, error) {
	if err := stream.CloseSend(); err != nil {
		return nil, err
	}
	var out []byte
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, resp.GetPayload().GetData()...)
	}
}
