package client

import (
	"context"
	"net"

	cbpb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/callback"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/domain"
	"google.golang.org/grpc"
)

const callbackEventFileUpdated uint64 = 1
const callbackEventDirNewFile uint64 = 2
const callbackEventFileDeleted uint64 = 3

type callbackServer struct {
	cbpb.UnimplementedClientCallbackServer
	client *Client
}

func (c *Client) startCallbackServer() (string, func() error, error) {
	lis, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		return "", nil, err
	}

	grpcServer := grpc.NewServer()
	cbpb.RegisterClientCallbackServer(grpcServer, &callbackServer{client: c})

	go func() {
		_ = grpcServer.Serve(lis)
	}()

	stopFn := func() error {
		grpcServer.Stop()
		return lis.Close()
	}

	return lis.Addr().String(), stopFn, nil
}

func (s *callbackServer) Invalidate(ctx context.Context, req *cbpb.InvalidateRequest) (*cbpb.InvalidateResponse, error) {
	_ = ctx
	if req == nil || req.Fid == nil {
		return &cbpb.InvalidateResponse{Success: false}, nil
	}

	fid := domain.FIDFromProto(req.Fid)
	eventType := req.NewVersion
	if eventType == 0 {
		eventType = callbackEventFileUpdated
	}

	if s.client == nil {
		return &cbpb.InvalidateResponse{Success: true}, nil
	}
	s.client.queueInvalidations(fid)

	switch eventType {
	case callbackEventDirNewFile:
		s.client.Notify("\n[NOTIFY] New file uploaded or folder added in your current directory. Run ls to see it.\n")
	case callbackEventFileDeleted:
		s.client.Notify("\n[NOTIFY] A file or folder was deleted from your current directory. Run ls to see the change.\n")
	default:
		s.client.Notify("\n[NOTIFY] File updated by another user. The next read fetches the new version.\n")
	}

	return &cbpb.InvalidateResponse{Success: true}, nil
}
