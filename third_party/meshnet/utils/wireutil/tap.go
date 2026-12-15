package wireutil

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"

	"github.com/containernetworking/plugins/pkg/ns"
	log "github.com/sirupsen/logrus"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

const tunDevice = "/dev/net/tun"

type ifreq struct {
	Name  [unix.IFNAMSIZ]byte
	Flags uint16
	_     [22]byte
}

// CreateOrAttachTAP opens an existing persistent TAP device or creates a new persistent TAP device
// with the given ifName inside the specified network namespace at podNsPath.
// Returns the open *os.File handle to the TAP device.
func CreateOrAttachTAP(podNsPath string, ifName string, ipCIDR string) (*os.File, error) {
	return CreateOrAttachTAPWithMTU(podNsPath, ifName, ipCIDR, 0)
}

// CreateOrAttachTAPWithMTU opens an existing persistent TAP device or creates a new persistent TAP device
// with the given ifName inside the specified network namespace at podNsPath and sets its MTU if > 0
// when created. Returns the open *os.File handle to the TAP device.
func CreateOrAttachTAPWithMTU(podNsPath string, ifName string, ipCIDR string, mtu int) (*os.File, error) {
	f, _, err := OpenOrCreateTAPWithMTU(podNsPath, ifName, ipCIDR, mtu)
	return f, err
}

// OpenOrCreateTAPWithMTU opens an existing persistent TAP device or creates a new persistent TAP device
// with the given ifName inside the specified network namespace at podNsPath and sets its MTU if > 0
// when created. Returns the open *os.File handle to the TAP device and whether it was newly created.
func OpenOrCreateTAPWithMTU(podNsPath string, ifName string, ipCIDR string, mtu int) (*os.File, bool, error) {
	podNs, err := ns.GetNS(podNsPath)
	if err != nil {
		return nil, false, fmt.Errorf("could not open netns %s: %w", podNsPath, err)
	}
	defer podNs.Close()

	var tapFile *os.File
	var created bool

	err = podNs.Do(func(_ ns.NetNS) error {
		_, err := netlink.LinkByName(ifName)
		var notFound netlink.LinkNotFoundError
		if err != nil && !errors.As(err, &notFound) {
			return fmt.Errorf("failed to check link %s in netns %s: %w", ifName, podNsPath, err)
		}
		created = err != nil

		// Open the TAP non-blocking so that os.NewFile registers it with the Go
		// runtime poller. Reads and writes then park the calling goroutine on
		// EAGAIN instead of holding an OS thread for each wire, and Close
		// unblocks a pending Read. Do not call Fd() on the returned file: it
		// switches the descriptor back to blocking mode.
		fd, err := unix.Open(tunDevice, unix.O_RDWR|unix.O_NONBLOCK, 0)
		if err != nil {
			return fmt.Errorf("failed to open %s in netns %s: %w", tunDevice, podNsPath, err)
		}

		var ifr ifreq
		copy(ifr.Name[:], []byte(ifName))
		ifr.Flags = unix.IFF_TAP | unix.IFF_NO_PI

		_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(unix.TUNSETIFF), uintptr(unsafe.Pointer(&ifr)))
		if errno != 0 {
			unix.Close(fd)
			return fmt.Errorf("TUNSETIFF failed for %s in netns %s: %v", ifName, podNsPath, errno)
		}

		if created {
			link, err := netlink.LinkByName(ifName)
			if err != nil {
				unix.Close(fd)
				return fmt.Errorf("failed to find link %s inside netns %s: %w", ifName, podNsPath, err)
			}

			// Increase txqueuelen for high-throughput packet processing (configurable via LINK_TXQUEUELEN)
			txqLen := GetLinkTxQLen()
			if err := netlink.LinkSetTxQLen(link, txqLen); err != nil {
				log.Warnf("CreateOrAttachTAP: failed to set txqueuelen %d on %s in netns %s: %v", txqLen, ifName, podNsPath, err)
			}

			if mtu > 0 {
				if err := netlink.LinkSetMTU(link, mtu); err != nil {
					unix.Close(fd)
					return fmt.Errorf("failed to set MTU %d on %s in netns %s: %w", mtu, ifName, podNsPath, err)
				}
			}

			// A TAP reports operstate "unknown" until its carrier first changes,
			// and a NOS that reads operstate (e.g. cdnos) keeps such a port down.
			// Cycle carrier once so that the kernel settles operstate to "up".
			if err := cycleCarrier(fd); err != nil {
				log.Warnf("CreateOrAttachTAP: failed to settle operstate of %s in netns %s: %v", ifName, podNsPath, err)
			}

			if err := netlink.LinkSetUp(link); err != nil {
				unix.Close(fd)
				return fmt.Errorf("failed to set %s UP in netns %s: %w", ifName, podNsPath, err)
			}

			if ipCIDR != "" {
				addr, err := netlink.ParseAddr(ipCIDR)
				if err != nil {
					unix.Close(fd)
					return fmt.Errorf("failed to parse CIDR %q for %s: %w", ipCIDR, ifName, err)
				}
				if err := netlink.AddrAdd(link, addr); err != nil {
					if !os.IsExist(err) && !strings.Contains(err.Error(), "file exists") && !errors.Is(err, unix.EEXIST) {
						unix.Close(fd)
						return fmt.Errorf("failed to add IP %s to %s inside netns %s: %w", ipCIDR, ifName, podNsPath, err)
					}
				}
			}
		}

		// Make device persistent only after initial setup succeeds so a failed
		// creation cleans up the TAP when fd is closed.
		_, _, errno = unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(unix.TUNSETPERSIST), 1)
		if errno != 0 {
			unix.Close(fd)
			return fmt.Errorf("TUNSETPERSIST failed for %s in netns %s: %v", ifName, podNsPath, errno)
		}

		tapFile = os.NewFile(uintptr(fd), ifName)
		return nil
	})

	if err != nil {
		return nil, false, err
	}

	if created {
		// Disable tx offload inside the netns (log warning if non-fatal)
		if err := SetTxChecksumOff(ifName, podNsPath); err != nil {
			log.Warnf("CreateOrAttachTAP: failed to disable tx checksum on %s inside netns %s: %v", ifName, podNsPath, err)
		}
	}

	return tapFile, created, nil
}

// cycleCarrier turns the carrier of the TAP device behind fd off and on again.
// It requires Linux 5.0 or later.
func cycleCarrier(fd int) error {
	for _, carrier := range []int32{0, 1} {
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(unix.TUNSETCARRIER), uintptr(unsafe.Pointer(&carrier))); errno != 0 {
			return fmt.Errorf("TUNSETCARRIER(%d) failed: %w", carrier, errno)
		}
	}
	return nil
}

// SetTAPCarrier sets the carrier (IFF_LOWER_UP) of the TAP device behind f.
// Attaching a queue turns carrier on, so SetTAPCarrier must be called again
// after the device is re-attached. It requires Linux 5.0 or later.
func SetTAPCarrier(f *os.File, up bool) error {
	if f == nil {
		return fmt.Errorf("nil TAP handle")
	}
	rc, err := f.SyscallConn()
	if err != nil {
		return fmt.Errorf("failed to get raw conn for %s: %w", f.Name(), err)
	}
	var carrier int32
	if up {
		carrier = 1
	}
	var errno syscall.Errno
	if err := rc.Control(func(fd uintptr) {
		_, _, errno = unix.Syscall(unix.SYS_IOCTL, fd, uintptr(unix.TUNSETCARRIER), uintptr(unsafe.Pointer(&carrier)))
	}); err != nil {
		return fmt.Errorf("failed to access %s: %w", f.Name(), err)
	}
	if errno != 0 {
		return fmt.Errorf("TUNSETCARRIER(%t) failed for %s: %w", up, f.Name(), errno)
	}
	return nil
}
