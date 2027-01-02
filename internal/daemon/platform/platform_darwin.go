package platform

// Constants of sys/resource.h that x/sys/unix does not define.
const (
	prioDarwinThread = 3
	iopolThrottle    = 3
)

// ioPolicy is the disk IO policy of the calling thread.
func ioPolicy() (int, error) {
	panic("not implemented")
}
