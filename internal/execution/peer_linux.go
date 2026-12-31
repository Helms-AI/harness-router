package execution

import "golang.org/x/sys/unix"

func credentials(fd int) (int, int, error) {
	user, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return 0, 0, err
	}
	return int(user.Uid), int(user.Pid), nil
}
