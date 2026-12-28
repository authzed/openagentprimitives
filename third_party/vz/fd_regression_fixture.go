//go:build darwin && vzfdregression

package vz

/*
#cgo CFLAGS: -x objective-c -fno-objc-arc
#cgo LDFLAGS: -lproc
#import <Foundation/Foundation.h>
#include <fcntl.h>
#include <libproc.h>
#include <stdint.h>
#include <sys/stat.h>
#include <unistd.h>

// Implements only the selectors the real conversion reads. This fixture owns
// fd, as Apple's VZVirtioSocketConnection contract requires, but starts no VM.
@interface OAPFDRegressionOwner : NSObject {
    int _fd;
    int _guardFD;
}
- (instancetype)initWithFD:(int)fd;
- (int)fileDescriptor;
- (uint32_t)sourcePort;
- (uint32_t)destinationPort;
- (BOOL)hasOriginalResource;
@end

@implementation OAPFDRegressionOwner
- (instancetype)initWithFD:(int)fd {
    self = [super init];
    if (self) {
        _fd = fd;
        // Never expose this duplicate to the converter. It pins the original
        // socket/vnode identity even if the converter closes the borrowed fd.
        _guardFD = fd >= 0 ? fcntl(fd, F_DUPFD_CLOEXEC, 0) : -1;
    }
    return self;
}
- (int)fileDescriptor { return _fd; }
- (uint32_t)sourcePort { return 12345; }
- (uint32_t)destinationPort { return 5053; }
- (BOOL)hasOriginalResource {
    struct stat current, pinned;
    if (_fd < 0 || _guardFD < 0 || fstat(_fd, &current) != 0 ||
        fstat(_guardFD, &pinned) != 0) { return NO; }
    if (S_ISSOCK(pinned.st_mode)) {
        struct socket_fdinfo a = {0}, b = {0};
        if (!S_ISSOCK(current.st_mode) ||
            proc_pidfdinfo(getpid(), _fd, PROC_PIDFDSOCKETINFO, &a, sizeof(a)) != sizeof(a) ||
            proc_pidfdinfo(getpid(), _guardFD, PROC_PIDFDSOCKETINFO, &b, sizeof(b)) != sizeof(b)) {
            return NO;
        }
        // soi_so is Darwin's opaque socket handle. A duplicate pins that
        // socket, preventing identity reuse; zero/unknown handles fail closed.
        return a.psi.soi_so != 0 && a.psi.soi_so == b.psi.soi_so;
    }
    // Regular-file fixtures are private, unshared temp files. Pinning the
    // vnode prevents inode reuse; no fixture reopens the same path.
    return S_ISREG(pinned.st_mode) && S_ISREG(current.st_mode) &&
        current.st_dev == pinned.st_dev && current.st_ino == pinned.st_ino;
}
- (void)dealloc {
    // Every release, including early-error cleanup, checks identity itself.
    // Never close an unknown or replacement resource based on its integer.
    if ([self hasOriginalResource]) { close(_fd); }
    if (_guardFD >= 0) { close(_guardFD); }
    [super dealloc];
}
@end

static void *fdRegressionNewOwner(int fd) {
    return [[OAPFDRegressionOwner alloc] initWithFD:fd];
}
static int fdRegressionOwnerHasOriginal(void *p) {
    return [(OAPFDRegressionOwner *)p hasOriginalResource];
}
static void fdRegressionReleaseOwner(void *p) {
    [(OAPFDRegressionOwner *)p release];
}
*/
import "C"
import "unsafe"

func fdRegressionNewOwner(fd int) unsafe.Pointer {
	return C.fdRegressionNewOwner(C.int(fd))
}

func fdRegressionOwnerHasOriginal(p unsafe.Pointer) bool {
	return C.fdRegressionOwnerHasOriginal(p) != 0
}

func fdRegressionReleaseOwner(p unsafe.Pointer) {
	C.fdRegressionReleaseOwner(p)
}
