#pragma once

#include <errno.h>
#include <fcntl.h>
#include <string.h>
#include <sys/socket.h>
#include <unistd.h>

#define L3B_BACKING_MESSAGE 1

/* Consume the private launch channel and return exactly one CLOEXEC FD. */
static inline int
l3b_receive_backing(int channel) {
	if (fcntl(channel, F_SETFD, FD_CLOEXEC) < 0) {
		const int error = errno;
		close(channel);
		errno = error;
		return -1;
	}
	unsigned char payload = 0;
	struct iovec buffer = {
		.iov_base = &payload, .iov_len = sizeof(payload)
	};
	_Alignas(struct cmsghdr) unsigned char control[CMSG_SPACE(sizeof(int))];
	struct msghdr message = {
		.msg_iov = &buffer,
		.msg_iovlen = 1,
		.msg_control = control,
	};
	ssize_t bytes;
	do {
		message.msg_controllen = sizeof(control);
		bytes = recvmsg(channel, &message, MSG_CMSG_CLOEXEC);
	} while (bytes < 0 && errno == EINTR);
	const int error = errno;
	close(channel);
	if (bytes < 0) {
		errno = error;
		return -1;
	}

	// The buffer fits one control header, but padding may fit a second FD.
	_Static_assert(
		sizeof(control) < 2 * CMSG_SPACE(0), "one control header"
	);
	struct cmsghdr *rights = CMSG_FIRSTHDR(&message);
	if (rights != NULL && rights->cmsg_level == SOL_SOCKET &&
	    rights->cmsg_type == SCM_RIGHTS &&
	    rights->cmsg_len >= CMSG_LEN(0) &&
	    rights->cmsg_len <= message.msg_controllen) {
		if (rights->cmsg_len == CMSG_LEN(sizeof(int)) && bytes == 1 &&
		    payload == L3B_BACKING_MESSAGE &&
		    (message.msg_flags & (MSG_TRUNC | MSG_CTRUNC)) == 0) {
			int descriptor;
			memcpy(&descriptor,
			       CMSG_DATA(rights),
			       sizeof(descriptor));
			return descriptor;
		}
		const size_t count =
			(rights->cmsg_len - CMSG_LEN(0)) / sizeof(int);
		for (size_t index = 0; index < count; ++index) {
			int descriptor;
			memcpy(&descriptor,
			       CMSG_DATA(rights) + index * sizeof(int),
			       sizeof(descriptor));
			close(descriptor);
		}
	}
	errno = EPROTO;
	return -1;
}
