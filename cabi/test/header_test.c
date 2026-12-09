/* Calls the C ABI through its generated header, as an Apple or C consumer would: create a client, read its
 * status, read its node key, close it, and see the errors the conventions promise. Built and run by
 * scripts/check-cabi.sh on Linux; the Apple jobs link the same header into each slice. */
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "libsilodirect.h"

static int failures;

#define CHECK(cond, ...)                                                       \
	do {                                                                   \
		if (!(cond)) {                                                 \
			failures++;                                            \
			fprintf(stderr, "FAIL line %d: ", __LINE__);           \
			fprintf(stderr, __VA_ARGS__);                          \
			fprintf(stderr, "\n");                                 \
		}                                                              \
	} while (0)

/* expect_error checks that err is the error text want, or starts with it followed by ": ", and frees it. */
static void expect_error(const char *what, char *err, const char *want) {
	size_t n = strlen(want);
	CHECK(err != NULL, "%s: no error, want %s", what, want);
	if (err != NULL) {
		CHECK(strncmp(err, want, n) == 0 && (err[n] == '\0' || (err[n] == ':' && err[n + 1] == ' ')),
		      "%s: error %s, want %s", what, err, want);
		silodirect_free(err);
	}
}

int main(void) {
	uintptr_t h = 0;
	unsigned char key[32], got[32];
	char *err, *text;

	/* New, with no key: the library makes one. */
	err = silodirect_new("https://media.example.test", "device-1", NULL, 0, &h);
	CHECK(err == NULL, "new: %s", err ? err : "");
	CHECK(h != 0, "new: the handle is 0");
	if (err != NULL) {
		silodirect_free(err);
		return 1;
	}

	/* Status is JSON with a generation and an action list. */
	text = silodirect_status(h);
	CHECK(text != NULL, "status: NULL for an open handle");
	if (text != NULL) {
		CHECK(strstr(text, "\"generation\"") != NULL, "status: no generation in %s", text);
		CHECK(strstr(text, "\"actions\"") != NULL, "status: no actions in %s", text);
		silodirect_free(text);
	}

	/* The node key is 32 bytes, and a key passed to New comes back unchanged. */
	CHECK(silodirect_node_key(h, got) == 32, "node_key: not 32 bytes for a made key");
	memset(key, 7, sizeof key);
	uintptr_t h2 = 0;
	err = silodirect_new("https://media.example.test", "device-2", key, 32, &h2);
	CHECK(err == NULL, "new with a key: %s", err ? err : "");
	if (err == NULL) {
		CHECK(silodirect_node_key(h2, got) == 32 && memcmp(key, got, 32) == 0, "node_key: not the key passed to new");
		err = silodirect_close(h2);
		CHECK(err == NULL, "close h2: %s", err ? err : "");
		if (err != NULL) {
			silodirect_free(err);
		}
	} else {
		silodirect_free(err);
	}

	/* A bad base URL and a missing out-parameter are invalid_argument. */
	uintptr_t bad = 0;
	expect_error("new with a bad URL", silodirect_new("ftp://media.example.test", "device-1", NULL, 0, &bad), "invalid_argument");
	CHECK(bad == 0, "new with a bad URL: wrote a handle");
	expect_error("new without out", silodirect_new("https://media.example.test", "device-1", NULL, 0, NULL), "invalid_argument");
	expect_error("set_capability on an unknown handle", silodirect_set_capability(h + 1000, "{}"), "invalid_argument");

	/* Close ends the handle once; a second close says closed, and status of a closed handle is NULL. */
	err = silodirect_close(h);
	CHECK(err == NULL, "close: %s", err ? err : "");
	if (err != NULL) {
		silodirect_free(err);
	}
	expect_error("second close", silodirect_close(h), "closed");
	CHECK(silodirect_status(h) == NULL, "status: not NULL after close");

	if (failures != 0) {
		fprintf(stderr, "%d check(s) failed\n", failures);
		return 1;
	}
	puts("ok: the C ABI created, read and closed a client");
	return 0;
}
