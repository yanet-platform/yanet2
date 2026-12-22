package aclshm

// The IP protocol numbers of the transport specific attributes.
const (
	ipProtoICMPv4 uint8 = 1
	ipProtoTCP    uint8 = 6
	ipProtoUDP    uint8 = 17
	ipProtoICMPv6 uint8 = 58
)

// pathFlags selects the classifier paths a rule can match.
type pathFlags struct {
	Plain, TCP, UDP, ICMP bool
}
