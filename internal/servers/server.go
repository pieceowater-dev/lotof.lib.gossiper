package servers

import (
	"log/slog"
	"sync"
)

type Server interface {
	Start() error
	Stop() error
}

type ServerManager struct {
	servers []Server
}

func NewServerManager() *ServerManager {
	return &ServerManager{}
}

func (sm *ServerManager) AddServer(server Server) {
	sm.servers = append(sm.servers, server)
}

func (sm *ServerManager) StartAll() {

	var wg sync.WaitGroup
	for _, server := range sm.servers {
		wg.Add(1)
		go func(s Server) {
			defer wg.Done()
			if err := s.Start(); err != nil {
				slog.Error("server stopped with an error", slog.Any("error", err))
			}
		}(server)
	}
	wg.Wait()

}

func (sm *ServerManager) StopAll() {
	for _, server := range sm.servers {
		if err := server.Stop(); err != nil {
			slog.Error("server failed to stop", slog.Any("error", err))
		}
	}
}
