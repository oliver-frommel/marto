package memory

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"

	"github.com/sarcastic-metal/sarcastic/internal/domain"
	"github.com/sarcastic-metal/sarcastic/internal/store"
)

// Store is a thread-safe in-memory store used for Phase 0 contract testing.
// Phase 1 adds internal/store/sqlite behind the same store.Store interface.
type Store struct {
	mu        sync.RWMutex
	nodes     map[string]*domain.Node
	ports     map[string]*domain.Port
	inventory map[string]*domain.Inventory
	bios      map[string][]domain.BIOSSetting
	firmware  map[string][]domain.FirmwareComponent
	media     map[string]map[string][]byte
}

func New() *Store {
	return &Store{
		nodes:     make(map[string]*domain.Node),
		ports:     make(map[string]*domain.Port),
		inventory: make(map[string]*domain.Inventory),
		bios:      make(map[string][]domain.BIOSSetting),
		firmware:  make(map[string][]domain.FirmwareComponent),
		media:     make(map[string]map[string][]byte),
	}
}

func cloneNode(n *domain.Node) (*domain.Node, error) {
	b, err := json.Marshal(n)
	if err != nil {
		return nil, err
	}
	var out domain.Node
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func clonePort(p *domain.Port) (*domain.Port, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	var out domain.Port
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *Store) CreateNode(_ context.Context, node *domain.Node) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.nodes[node.UUID]; exists {
		return domain.Conflict("node with UUID %s already exists", node.UUID)
	}
	if node.Name != "" {
		for _, existing := range s.nodes {
			if existing.Name == node.Name {
				return domain.Conflict("node with name %q already exists", node.Name)
			}
		}
	}
	cp, err := cloneNode(node)
	if err != nil {
		return err
	}
	s.nodes[cp.UUID] = cp
	return nil
}

func (s *Store) findNodeLocked(ident string) (*domain.Node, bool) {
	if n, ok := s.nodes[ident]; ok {
		return n, true
	}
	for _, n := range s.nodes {
		if n.Name != "" && n.Name == ident {
			return n, true
		}
	}
	return nil, false
}

func (s *Store) GetNode(_ context.Context, ident string) (*domain.Node, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	n, ok := s.findNodeLocked(ident)
	if !ok {
		return nil, domain.NotFound("node %s could not be found", ident)
	}
	return cloneNode(n)
}

func (s *Store) ListNodes(_ context.Context, filter store.NodeFilter) ([]*domain.Node, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	keys := make([]string, 0, len(s.nodes))
	for id := range s.nodes {
		keys = append(keys, id)
	}
	sort.Strings(keys)

	result := make([]*domain.Node, 0, len(keys))
	pastMarker := filter.Marker == ""
	for _, id := range keys {
		if !pastMarker {
			if id == filter.Marker {
				pastMarker = true
			}
			continue
		}
		n := s.nodes[id]
		if filter.ProvisionState != "" && n.ProvisionState != filter.ProvisionState {
			continue
		}
		if filter.Maintenance != nil && n.Maintenance != *filter.Maintenance {
			continue
		}
		if filter.InstanceUUID != "" && (n.InstanceUUID == nil || *n.InstanceUUID != filter.InstanceUUID) {
			continue
		}
		cp, err := cloneNode(n)
		if err != nil {
			return nil, err
		}
		result = append(result, cp)
		if filter.Limit > 0 && len(result) >= filter.Limit {
			break
		}
	}
	return result, nil
}

func (s *Store) UpdateNode(_ context.Context, node *domain.Node) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.nodes[node.UUID]; !ok {
		return domain.NotFound("node %s could not be found", node.UUID)
	}
	if node.Name != "" {
		for _, existing := range s.nodes {
			if existing.UUID != node.UUID && existing.Name == node.Name {
				return domain.Conflict("node with name %q already exists", node.Name)
			}
		}
	}
	cp, err := cloneNode(node)
	if err != nil {
		return err
	}
	s.nodes[cp.UUID] = cp
	return nil
}

func (s *Store) DeleteNode(_ context.Context, ident string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	n, ok := s.findNodeLocked(ident)
	if !ok {
		return domain.NotFound("node %s could not be found", ident)
	}
	delete(s.nodes, n.UUID)
	delete(s.inventory, n.UUID)
	delete(s.bios, n.UUID)
	delete(s.firmware, n.UUID)
	delete(s.media, n.UUID)
	for pid, p := range s.ports {
		if p.NodeUUID == n.UUID {
			delete(s.ports, pid)
		}
	}
	return nil
}

func (s *Store) CreatePort(_ context.Context, port *domain.Port) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.nodes[port.NodeUUID]; !ok {
		return domain.NotFound("node %s could not be found", port.NodeUUID)
	}
	addr := strings.ToLower(port.Address)
	for _, existing := range s.ports {
		if strings.ToLower(existing.Address) == addr {
			return domain.Conflict("port with MAC address %s already exists", port.Address)
		}
	}
	cp, err := clonePort(port)
	if err != nil {
		return err
	}
	cp.Address = addr
	s.ports[cp.UUID] = cp
	return nil
}

func (s *Store) GetPort(_ context.Context, uuid string) (*domain.Port, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	p, ok := s.ports[uuid]
	if !ok {
		return nil, domain.NotFound("port %s could not be found", uuid)
	}
	return clonePort(p)
}

func (s *Store) ListPorts(_ context.Context, nodeUUID string) ([]*domain.Port, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	keys := make([]string, 0, len(s.ports))
	for id := range s.ports {
		keys = append(keys, id)
	}
	sort.Strings(keys)

	result := make([]*domain.Port, 0)
	for _, id := range keys {
		p := s.ports[id]
		if nodeUUID != "" && p.NodeUUID != nodeUUID {
			continue
		}
		cp, err := clonePort(p)
		if err != nil {
			return nil, err
		}
		result = append(result, cp)
	}
	return result, nil
}

func (s *Store) UpdatePort(_ context.Context, port *domain.Port) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.ports[port.UUID]; !ok {
		return domain.NotFound("port %s could not be found", port.UUID)
	}
	cp, err := clonePort(port)
	if err != nil {
		return err
	}
	s.ports[cp.UUID] = cp
	return nil
}

func (s *Store) DeletePort(_ context.Context, uuid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.ports[uuid]; !ok {
		return domain.NotFound("port %s could not be found", uuid)
	}
	delete(s.ports, uuid)
	return nil
}

func (s *Store) SaveInventory(_ context.Context, nodeUUID string, inv *domain.Inventory) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inventory[nodeUUID] = inv
	return nil
}

func (s *Store) GetInventory(_ context.Context, nodeUUID string) (*domain.Inventory, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	inv, ok := s.inventory[nodeUUID]
	if !ok {
		return nil, domain.NotFound("inventory for node %s not found", nodeUUID)
	}
	return inv, nil
}

func (s *Store) SaveBIOSSettings(_ context.Context, nodeUUID string, settings []domain.BIOSSetting) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]domain.BIOSSetting, len(settings))
	copy(cp, settings)
	s.bios[nodeUUID] = cp
	return nil
}

func (s *Store) GetBIOSSettings(_ context.Context, nodeUUID string) ([]domain.BIOSSetting, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := make([]domain.BIOSSetting, len(s.bios[nodeUUID]))
	copy(cp, s.bios[nodeUUID])
	return cp, nil
}

func (s *Store) SaveFirmwareComponents(_ context.Context, nodeUUID string, components []domain.FirmwareComponent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]domain.FirmwareComponent, len(components))
	copy(cp, components)
	s.firmware[nodeUUID] = cp
	return nil
}

func (s *Store) GetFirmwareComponents(_ context.Context, nodeUUID string) ([]domain.FirmwareComponent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := make([]domain.FirmwareComponent, len(s.firmware[nodeUUID]))
	copy(cp, s.firmware[nodeUUID])
	return cp, nil
}

func (s *Store) SaveNodeMedia(_ context.Context, nodeUUID, name string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.media[nodeUUID] == nil {
		s.media[nodeUUID] = make(map[string][]byte)
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	s.media[nodeUUID][name] = cp
	return nil
}

func (s *Store) GetNodeMedia(_ context.Context, nodeUUID, name string) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if m, ok := s.media[nodeUUID]; ok {
		if data, ok := m[name]; ok {
			cp := make([]byte, len(data))
			copy(cp, data)
			return cp, nil
		}
	}
	return nil, domain.NotFound("media %s for node %s not found", name, nodeUUID)
}

func (s *Store) DeleteNodeMedia(_ context.Context, nodeUUID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.media, nodeUUID)
	return nil
}

func (s *Store) Close() error { return nil }
