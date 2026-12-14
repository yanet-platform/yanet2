package l3boperator

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"

	"gopkg.in/yaml.v3"
)

type ServicesSnapshot struct {
	virtual  map[string]*desiredService
	modules  map[string]desiredModule
	Parents  map[string]bool
	Version  uint64
	Services []VIPService
}

type VIPService struct {
	retiring        map[string]bool
	VIP             netip.Addr
	Module          string
	VirtualServices []string
	BindingOrder    []string
	Parents         map[string]bool
}

var serviceName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,255}$`)

func (m *ServicesSnapshot) Modules() map[string]desiredModule { return m.modules }

func (m *ServicesSnapshot) HasInventory() bool { return m.modules != nil }

func (m *ServicesSnapshot) VirtualServices() map[string]*desiredService { return m.virtual }
func (m *VIPService) SetRetiring(names map[string]bool)                 { m.retiring = names }
func (m VIPService) HasRetiring() bool                                  { return len(m.retiring) != 0 }
func (m VIPService) Retiring(name string) bool                          { return m.retiring[name] }

// ReadServicesSnapshot never returns a partial inventory on validation failure.
func ReadServicesSnapshot(r io.Reader, size, limit int64, expected uint64) (*ServicesSnapshot, error) {
	doc, err := ReadServicesDocument(r, size, limit)
	if err != nil {
		return nil, err
	}
	fields := snapshotFields(doc)
	virtual, modules := fields["virtual_services"], fields["modules"]
	delete(fields, "virtual_services")
	delete(fields, "modules")
	order := fields["binding_order"]
	if (virtual != nil || modules != nil) && order == nil {
		return nil, errIncomplete
	}
	delete(fields, "binding_order")
	v, rows := fields["version"], fields["services"]
	parents := fields["parents"]
	if (len(fields) != 2 && !(len(fields) == 3 && parents != nil)) || v == nil || v.Tag != "!!int" || rows == nil || rows.Kind != yaml.SequenceNode {
		return nil, errors.New("services.yaml: expected version and services list")
	}
	var version uint64
	if expected == 0 || v.Decode(&version) != nil || version != expected {
		return nil, errors.New("services.yaml: invalid or unexpected version")
	}
	out := &ServicesSnapshot{Version: version, Services: make([]VIPService, 0, len(rows.Content))}
	if parents != nil {
		if parents.Kind != yaml.SequenceNode {
			return nil, errIncomplete
		}
		out.Parents = map[string]bool{}
		for _, name := range parents.Content {
			if name.Tag != "!!str" || !serviceName.MatchString(name.Value) || out.Parents[name.Value] {
				return nil, errIncomplete
			}
			out.Parents[name.Value] = true
		}
	}
	vips := map[netip.Addr]bool{}
	names := map[string]bool{}
	for idx, row := range rows.Content {
		f := snapshotFields(row)
		vip, module, vs := f["vip"], f["module"], f["virtual_services"]
		if len(f) != 3 || vip == nil || vip.Tag != "!!str" || module == nil || module.Tag != "!!str" ||
			!serviceName.MatchString(module.Value) || vs == nil || vs.Kind != yaml.SequenceNode || len(vs.Content) == 0 {
			return nil, fmt.Errorf("services.yaml: invalid services[%d]", idx)
		}
		addr, err := netip.ParseAddr(vip.Value)
		if err != nil || addr.Zone() != "" || vips[addr.Unmap()] {
			return nil, fmt.Errorf("services.yaml: invalid or duplicate VIP at services[%d]", idx)
		}
		vips[addr.Unmap()] = true
		entry := VIPService{VIP: addr.Unmap(), Module: module.Value, Parents: out.Parents}
		for j, name := range vs.Content {
			if name.Tag != "!!str" || !serviceName.MatchString(name.Value) || names[name.Value] {
				return nil, fmt.Errorf("services.yaml: invalid or duplicate services[%d].virtual_services[%d]", idx, j)
			}
			names[name.Value] = true
			entry.VirtualServices = append(entry.VirtualServices, name.Value)
		}
		out.Services = append(out.Services, entry)
	}
	if order != nil {
		if order.Kind != yaml.MappingNode {
			return nil, errIncomplete
		}
		orders := map[string][]string{}
		owner := map[string]string{}
		for module, list := range snapshotFields(order) {
			orders[module] = []string{}
			if !serviceName.MatchString(module) || list.Kind != yaml.SequenceNode {
				return nil, errIncomplete
			}
			for _, name := range list.Content {
				if name.Tag != "!!str" || !serviceName.MatchString(name.Value) || owner[name.Value] != "" {
					return nil, errIncomplete
				}
				owner[name.Value] = module
				orders[module] = append(orders[module], name.Value)
			}
		}
		for idx := range out.Services {
			row := &out.Services[idx]
			row.BindingOrder = orders[row.Module]
			for _, name := range row.VirtualServices {
				if owner[name] != row.Module {
					return nil, errIncomplete
				}
			}
		}
		if virtual != nil || modules != nil {
			if err := out.LoadInventory(virtual, modules, orders); err != nil {
				return nil, err
			}
			if len(owner) != len(out.VirtualServices()) {
				return nil, errIncomplete
			}
		}
	}
	return out, nil
}

func snapshotFields(n *yaml.Node) map[string]*yaml.Node {
	if n.Kind != yaml.MappingNode {
		return nil
	}
	fields := map[string]*yaml.Node{}
	for idx := 0; idx < len(n.Content); idx += 2 {
		fields[n.Content[idx].Value] = n.Content[idx+1]
	}
	return fields
}
