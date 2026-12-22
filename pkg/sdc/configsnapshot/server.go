/*
Copyright 2026 Nokia.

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

package configsnapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"

	"github.com/henderiw/logger/log"
	configv1 "github.com/sdcio/config-server/apis/config/v1"
	"github.com/sdcio/sdc-protos/config_read"
	sdcpb "github.com/sdcio/sdc-protos/sdcpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
)

const (
	// addressEnvVar overrides the address the service listens on.
	addressEnvVar = "SDC_CONFIG_SNAPSHOT_ADDRESS"
	// defaultAddress is loopback: payloads cross the connection in clear, so it
	// must stay inside the pod.
	defaultAddress = "127.0.0.1:56010"
	// maxMsgSize matches the data-server's max-recv-msg-size.
	maxMsgSize = 24 * 1024 * 1024
)

// Address returns the address the service listens on.
func Address() string {
	if address, found := os.LookupEnv(addressEnvVar); found {
		return address
	}
	return defaultAddress
}

// Server is the ConfigSnapshotService the data-server in the same pod keeps
// its intents in. Requests and responses carry payloads in clear; with
// a keyring they are encrypted in the TargetSnapshot.
type Server struct {
	config_read.UnimplementedConfigSnapshotServiceServer

	address string
	store   *Store
}

// NewServer returns a Server for store. AddToManager starts it.
func NewServer(address string, store *Store) *Server {
	return &Server{address: address, store: store}
}

// AddToManager makes the server start and stop with mgr.
func (s *Server) AddToManager(mgr ctrl.Manager) error {
	return mgr.Add(s)
}

// Start serves until ctx is done.
func (s *Server) Start(ctx context.Context) error {
	log := log.FromContext(ctx).With("component", "config-snapshot-server", "address", s.address)

	lis, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.address)
	if err != nil {
		return fmt.Errorf("config snapshot server: %w", err)
	}
	srv := grpc.NewServer(grpc.MaxRecvMsgSize(maxMsgSize))
	config_read.RegisterConfigSnapshotServiceServer(srv, s)

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(lis) }()
	log.Info("config snapshot server started")

	select {
	case <-ctx.Done():
		srv.GracefulStop()
		return nil
	case err := <-errCh:
		return err
	}
}

// Get returns what was last applied for one Config.
func (s *Server) Get(ctx context.Context, req *config_read.GetConfigRequest) (*config_read.GetConfigResponse, error) {
	target, err := targetKey(req.GetTargetNamespace(), req.GetTargetName())
	if err != nil {
		return nil, err
	}
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	snap, err := s.store.Get(ctx, target)
	if err != nil {
		return nil, toStatus(err)
	}
	if snap != nil {
		if spec, ok := snap.Spec.Configs[req.GetName()]; ok {
			entry, err := s.toEntry(target, req.GetName(), spec)
			if err != nil {
				return nil, toStatus(err)
			}
			return &config_read.GetConfigResponse{Config: entry}, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "config %s/%s is not applied on target %s", target.Namespace, req.GetName(), target)
}

// List returns what was last applied for every Config of a target. It fails if
// any entry cannot be opened: with an intent missing, the data-server would
// compute the wrong device changes.
func (s *Server) List(ctx context.Context, req *config_read.ListConfigRequest) (*config_read.ListConfigResponse, error) {
	target, err := targetKey(req.GetTargetNamespace(), req.GetTargetName())
	if err != nil {
		return nil, err
	}
	snap, err := s.store.GetReadable(ctx, target)
	if err != nil {
		return nil, toStatus(err)
	}
	rsp := &config_read.ListConfigResponse{}
	if snap == nil {
		return rsp, nil
	}
	for name, spec := range snap.Spec.Configs {
		entry, err := s.toEntry(target, name, spec)
		if err != nil {
			return nil, toStatus(err)
		}
		rsp.Config = append(rsp.Config, entry)
	}
	return rsp, nil
}

// Modify records a Config as applied, with the fields the transactor announced
// for it.
func (s *Server) Modify(ctx context.Context, req *config_read.ModifyConfigRequest) (*config_read.ModifyConfigResponse, error) {
	target, err := targetKey(req.GetTargetNamespace(), req.GetTargetName())
	if err != nil {
		return nil, err
	}
	entry := req.GetConfig()
	if entry.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "config.name is required")
	}
	spec, plain, err := fromEntry(entry)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "config %s: %v", entry.GetName(), err)
	}
	if err := s.store.put(ctx, target, entry.GetName(), spec, plain); err != nil {
		return nil, toStatus(err)
	}
	return &config_read.ModifyConfigResponse{}, nil
}

// Delete records that a Config is no longer applied. It succeeds if it was not.
func (s *Server) Delete(ctx context.Context, req *config_read.DeleteConfigRequest) (*config_read.DeleteConfigResponse, error) {
	target, err := targetKey(req.GetTargetNamespace(), req.GetTargetName())
	if err != nil {
		return nil, err
	}
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	if err := s.store.remove(ctx, target, req.GetName()); err != nil {
		return nil, toStatus(err)
	}
	return &config_read.DeleteConfigResponse{}, nil
}

func targetKey(namespace, name string) (types.NamespacedName, error) {
	if namespace == "" || name == "" {
		return types.NamespacedName{}, status.Error(codes.InvalidArgument, "target_namespace and target_name are required")
	}
	return types.NamespacedName{Namespace: namespace, Name: name}, nil
}

func toStatus(err error) error {
	if errors.Is(err, ErrUnreadable) {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return status.Error(codes.Internal, err.Error())
}

// toEntry is the wire form of a snapshot entry.
func (s *Server) toEntry(target types.NamespacedName, name string, spec configv1.TargetSnapshotEntry) (*config_read.ConfigEntry, error) {
	plain, err := Open(s.store.keyring, spec.Payload)
	if err != nil {
		return nil, fmt.Errorf("%w: %s (key %q: %w)", ErrUnreadable, name, spec.Payload.KeyID, err)
	}
	var blobs []configv1.ConfigBlob
	if err := json.Unmarshal(plain, &blobs); err != nil {
		return nil, fmt.Errorf("config %s: %w", name, err)
	}
	entry := &config_read.ConfigEntry{
		Name:         name,
		Namespace:    target.Namespace,
		Priority:     int32(spec.Priority),
		NonRevertive: !spec.IsRevertive(),
		Orphan:       orphan(spec),
	}
	for _, blob := range blobs {
		entry.Config = append(entry.Config, &config_read.ConfigBlob{Path: blob.Path, Value: blob.Value.Raw})
	}
	for _, p := range spec.SensitivePaths {
		path, err := sdcpb.ParsePath(p)
		if err != nil {
			return nil, fmt.Errorf("config %s: sensitive path %q: %w", name, p, err)
		}
		entry.SensitivePaths = append(entry.SensitivePaths, path)
	}
	return entry, nil
}

// fromEntry is the snapshot form of a wire entry, without its payload, and the
// content to seal.
func fromEntry(entry *config_read.ConfigEntry) (configv1.TargetSnapshotEntry, []byte, error) {
	blobs := make([]configv1.ConfigBlob, 0, len(entry.GetConfig()))
	for _, blob := range entry.GetConfig() {
		blobs = append(blobs, configv1.ConfigBlob{
			Path:  blob.GetPath(),
			Value: runtime.RawExtension{Raw: blob.GetValue()},
		})
	}
	plain, err := json.Marshal(blobs)
	if err != nil {
		return configv1.TargetSnapshotEntry{}, nil, err
	}
	spec := configv1.TargetSnapshotEntry{Priority: int64(entry.GetPriority())}
	if entry.GetNonRevertive() {
		spec.Revertive = ptr.To(false)
	}
	if entry.GetOrphan() {
		spec.Lifecycle = &configv1.Lifecycle{DeletionPolicy: configv1.DeletionOrphan}
	}
	for _, p := range entry.GetSensitivePaths() {
		spec.SensitivePaths = append(spec.SensitivePaths, p.ToXPath(true))
	}
	return spec, plain, nil
}
