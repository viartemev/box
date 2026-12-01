// Package keychain stores box secrets in the macOS login keychain.
//
// It calls Security.framework directly rather than shelling out to security(1):
// an item is trusted to the binary that created it, so items written by box are
// readable without a prompt only by box. Items written through security(1) would
// trust security(1) itself, and any process could read them by running it.
package keychain

/*
#cgo LDFLAGS: -framework Security -framework CoreFoundation
#include <Security/Security.h>
#include <CoreFoundation/CoreFoundation.h>
#include <limits.h>
#include <stdlib.h>
#include <string.h>

static CFStringRef cfstr(const char *s) {
	return CFStringCreateWithCString(kCFAllocatorDefault, s, kCFStringEncodingUTF8);
}

static CFMutableDictionaryRef query(const char *service, const char *account) {
	CFMutableDictionaryRef q = CFDictionaryCreateMutable(kCFAllocatorDefault, 0,
		&kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFStringRef s = cfstr(service), a = cfstr(account);
	CFDictionarySetValue(q, kSecClass, kSecClassGenericPassword);
	CFDictionarySetValue(q, kSecAttrService, s);
	CFDictionarySetValue(q, kSecAttrAccount, a);
	CFRelease(s);
	CFRelease(a);
	return q;
}

static OSStatus kc_set(const char *service, const char *account, const void *data, int len) {
	CFMutableDictionaryRef q = query(service, account);
	CFDataRef d = CFDataCreate(kCFAllocatorDefault, data, len);
	// Update in place: the item keeps its access list, and a failed write
	// leaves the previous value instead of deleting it first.
	CFMutableDictionaryRef upd = CFDictionaryCreateMutable(kCFAllocatorDefault, 0,
		&kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFDictionarySetValue(upd, kSecValueData, d);
	OSStatus st = SecItemUpdate(q, upd);
	if (st == errSecItemNotFound) {
		CFDictionarySetValue(q, kSecValueData, d);
		st = SecItemAdd(q, NULL);
	}
	CFRelease(upd);
	CFRelease(d);
	CFRelease(q);
	return st;
}

static OSStatus kc_get(const char *service, const char *account, void **out, int *len) {
	CFMutableDictionaryRef q = query(service, account);
	CFDictionarySetValue(q, kSecReturnData, kCFBooleanTrue);
	CFDictionarySetValue(q, kSecMatchLimit, kSecMatchLimitOne);
	CFTypeRef res = NULL;
	OSStatus st = SecItemCopyMatching(q, &res);
	CFRelease(q);
	if (st != errSecSuccess) return st;
	CFIndex n = CFDataGetLength((CFDataRef)res);
	// malloc(0) may return NULL; one spare byte keeps "empty secret" apart from "no memory".
	*out = malloc(n + 1);
	if (*out == NULL || n > INT_MAX) {
		free(*out);
		*out = NULL;
		CFRelease(res);
		return errSecAllocate;
	}
	memcpy(*out, CFDataGetBytePtr((CFDataRef)res), n);
	*len = (int)n;
	CFRelease(res);
	return st;
}

// Existence check by attributes only: no secret data is requested, so macOS has
// nothing to ask the user about.
static OSStatus kc_exists(const char *service, const char *account) {
	CFMutableDictionaryRef q = query(service, account);
	CFDictionarySetValue(q, kSecReturnAttributes, kCFBooleanTrue);
	CFDictionarySetValue(q, kSecMatchLimit, kSecMatchLimitOne);
	CFTypeRef res = NULL;
	OSStatus st = SecItemCopyMatching(q, &res);
	CFRelease(q);
	if (res) CFRelease(res);
	return st;
}

static OSStatus kc_delete(const char *service, const char *account) {
	CFMutableDictionaryRef q = query(service, account);
	OSStatus st = SecItemDelete(q);
	CFRelease(q);
	return st;
}
*/
import "C"

import (
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
	"unsafe"
)

// service is shared by every secret of the package.
const service = "box"

const storeName = "Keychain"

// Available reports whether secrets can be stored at all. The login keychain
// is always there on macOS.
func Available() error { return nil }

// checkName refuses a name that C cannot carry as it is. It becomes a
// CFString: invalid UTF-8 gives NULL, which the query would pass on to
// Security.framework; a NUL byte would cut the name short and address
// another entry.
func checkName(name string) error {
	if name == "" || !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		return fmt.Errorf("keychain: недопустимое имя секрета %q", name)
	}
	return nil
}

func Set(name, value string) error {
	if err := checkName(name); err != nil {
		return err
	}
	cs, ca := C.CString(service), C.CString(name)
	defer C.free(unsafe.Pointer(cs))
	defer C.free(unsafe.Pointer(ca))
	if len(value) > math.MaxInt32 {
		return fmt.Errorf("keychain: %s: значение слишком большое", name)
	}
	data := C.CBytes([]byte(value))
	defer C.free(data)
	if st := C.kc_set(cs, ca, data, C.int(len(value))); st != C.errSecSuccess {
		return fmt.Errorf("keychain: запись %s: OSStatus %d", name, int(st))
	}
	return nil
}

func Get(name string) (string, error) {
	if err := checkName(name); err != nil {
		return "", err
	}
	cs, ca := C.CString(service), C.CString(name)
	defer C.free(unsafe.Pointer(cs))
	defer C.free(unsafe.Pointer(ca))
	var out unsafe.Pointer
	var n C.int
	st := C.kc_get(cs, ca, &out, &n)
	if st == C.errSecItemNotFound {
		return "", fmt.Errorf("%s: %w (box login %s)", name, ErrNotFound, name)
	}
	if st != C.errSecSuccess {
		return "", fmt.Errorf("keychain: чтение %s: OSStatus %d", name, int(st))
	}
	defer C.free(out)
	return C.GoStringN((*C.char)(out), n), nil
}

// Exists reports whether the secret is stored, without reading its value.
func Exists(name string) (bool, error) {
	if err := checkName(name); err != nil {
		return false, err
	}
	cs, ca := C.CString(service), C.CString(name)
	defer C.free(unsafe.Pointer(cs))
	defer C.free(unsafe.Pointer(ca))
	switch st := C.kc_exists(cs, ca); st {
	case C.errSecSuccess:
		return true, nil
	case C.errSecItemNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("keychain: проверка %s: OSStatus %d", name, int(st))
	}
}

func Delete(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	cs, ca := C.CString(service), C.CString(name)
	defer C.free(unsafe.Pointer(cs))
	defer C.free(unsafe.Pointer(ca))
	if st := C.kc_delete(cs, ca); st != C.errSecSuccess && st != C.errSecItemNotFound {
		return fmt.Errorf("keychain: удаление %s: OSStatus %d", name, int(st))
	}
	return nil
}
