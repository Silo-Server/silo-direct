/* Calls the C ABI through its generated header, as an Apple or C consumer would: create a client, read its
 * status, read its node key, close it, and see the errors the conventions promise. Built and run by
 * scripts/check-cabi.sh on Linux; the Apple jobs link the same header into each slice. */
#include <stdbool.h>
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

/* error_code copies the "code" member of the error JSON err into code, which holds n bytes, and returns code. It is empty
 * when err has no code member. */
static const char *error_code(const char *err, char *code, size_t n) {
	const char *p = strstr(err, "\"code\":\"");
	size_t i = 0;
	code[0] = '\0';
	if (p == NULL) {
		return code;
	}
	p += strlen("\"code\":\"");
	while (*p != '\0' && *p != '"' && i + 1 < n) {
		code[i++] = *p++;
	}
	code[i] = '\0';
	return code;
}

/* expect_error checks that err is error JSON whose code is want, and frees it. */
static void expect_error(const char *what, char *err, const char *want) {
	char code[64];
	CHECK(err != NULL, "%s: no error, want %s", what, want);
	if (err != NULL) {
		CHECK(err[0] == '{' && strcmp(error_code(err, code, sizeof code), want) == 0, "%s: error %s, want code %s", what, err, want);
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
	expect_error("refresh_capability on an unknown handle", silodirect_refresh_capability(h + 1000, "{}"), "invalid_argument");

	/* With no host an automatic device answers at once: regular, with a reason. A cancel that comes first ends the call. */
	text = NULL;
	err = silodirect_media_transport(h, 1, &text);
	CHECK(err == NULL, "media_transport: %s", err ? err : "");
	if (err != NULL) {
		silodirect_free(err);
	}
	CHECK(text != NULL && strstr(text, "\"media_transport\":\"regular\"") != NULL, "media_transport: %s", text ? text : "NULL");
	if (text != NULL) {
		silodirect_free(text);
	}
	silodirect_cancel(h, 3);
	expect_error("media_transport after its cancel", silodirect_media_transport(h, 3, &text), "cancelled");
	expect_error("media_transport without out", silodirect_media_transport(h, 4, NULL), "invalid_argument");
	expect_error("media_transport with call ID 0", silodirect_media_transport(h, 0, &text), "invalid_argument");

	/* With no host no search can run, so await_path returns at once with no error; a cancel that comes first ends the call. */
	err = silodirect_await_path(h, 12);
	CHECK(err == NULL, "await_path: %s", err ? err : "");
	if (err != NULL) {
		silodirect_free(err);
	}
	silodirect_cancel(h, 13);
	expect_error("await_path after its cancel", silodirect_await_path(h, 13), "cancelled");
	expect_error("await_path with call ID 0", silodirect_await_path(h, 0), "invalid_argument");

	/* The plan calls: a plan with no plan_id is invalid, a handle that names no staged plan is not ready, an action that
	 * is not pending is stale, and the calls with no result leave the client open. */
	char auth[] = "{\"bearer\":\"BEARERTOKEN\"}";
	expect_error("stage_plan with a plan that is not a plan", silodirect_stage_plan(h, 6, "{}", auth, &text), "invalid_argument");
	expect_error("stage_plan without out", silodirect_stage_plan(h, 7, "{}", auth, NULL), "invalid_argument");
	expect_error("stage_plan with an empty bearer", silodirect_stage_plan(h, 8, "{}", "{\"bearer\":\"\"}", &text), "invalid_argument");
	expect_error("stage_plan with no authorization", silodirect_stage_plan(h, 9, "{}", NULL, &text), "invalid_argument");
	expect_error("open_probe with a bearer that holds a space", silodirect_open_probe(h, 10, 1000, "{\"bearer\":\"a b\"}", &text), "invalid_argument");
	expect_error("open_probe without out", silodirect_open_probe(h, 11, 1000, auth, NULL), "invalid_argument");
	expect_error("update_authorization with a handle that is not live", silodirect_update_authorization(h, "1:plan", auth), "stale");
	expect_error("update_authorization with an empty bearer", silodirect_update_authorization(h, "1:plan", "{\"bearer\":\"\"}"), "invalid_argument");
	expect_error("activate_plan with no staged plan", silodirect_activate_plan(h, "1:plan"), "not_ready");
	expect_error("dismiss_action with no action", silodirect_dismiss_action(h, "a1", ""), "stale");
	silodirect_discard_plan(h, "1:plan");
	silodirect_close_plan(h, "1:plan");

	/* The background claim has no result to check; the call must link and leave the client open. */
	silodirect_set_background_active(h, true);
	silodirect_set_background_active(h, false);
	CHECK(silodirect_node_key(h, got) == 32, "node_key: the client closed after set_background_active");

	/* The enrollment and keep-warm calls have no result to check; they must link and leave the client open. */
	silodirect_retry_enrollment(h);
	silodirect_set_keep_warm(h, true);
	silodirect_set_keep_warm(h, false);
	CHECK(silodirect_node_key(h, got) == 32, "node_key: the client closed after retry_enrollment or set_keep_warm");

	/* Close ends the handle once; a second close says closed, and status of a closed handle is NULL. */
	err = silodirect_close(h);
	CHECK(err == NULL, "close: %s", err ? err : "");
	if (err != NULL) {
		silodirect_free(err);
	}
	expect_error("second close", silodirect_close(h), "closed");
	expect_error("set_capability on a closed handle", silodirect_set_capability(h, "{}"), "closed");
	expect_error("refresh_capability on a closed handle", silodirect_refresh_capability(h, "{}"), "closed");
	expect_error("media_transport on a closed handle", silodirect_media_transport(h, 5, &text), "closed");
	expect_error("await_path on a closed handle", silodirect_await_path(h, 14), "closed");
	CHECK(silodirect_status(h) == NULL, "status: not NULL after close");

	if (failures != 0) {
		fprintf(stderr, "%d check(s) failed\n", failures);
		return 1;
	}
	puts("ok: the C ABI created, read and closed a client");
	return 0;
}
