import { test } from 'node:test';
import assert from 'node:assert/strict';
import { errorStatus, errorText, readResponse } from './http';

// Deleting a result answers 204 with no body; reading it as JSON threw, and the UI
// hid every delete error (including 403) behind that.
test('an empty successful response is not an error', async () => {
  assert.equal(await readResponse(new Response(null, { status: 204 })), undefined);
  assert.deepEqual(await readResponse(new Response('{"status":"cancelled"}', { status: 200 })), {
    status: 'cancelled',
  });
});

// consoleFetch rejects failed calls with an HttpError: message from the API, code =
// HTTP status.
class HttpError extends Error {
  constructor(message: string, public code: number) {
    super(message);
  }
}

test('errorText shows the API message, not "Error: ..."', () => {
  assert.equal(
    errorText(new HttpError('needs delete batch/jobs in namespace oct-storage-bench', 403)),
    'needs delete batch/jobs in namespace oct-storage-bench',
  );
  assert.equal(errorText('plain'), 'plain');
});

test('errorStatus reads the HTTP status', () => {
  assert.equal(errorStatus(new HttpError('benchmark is not running', 409)), 409);
  assert.equal(errorStatus(new Error('network down')), undefined);
  assert.equal(errorStatus(undefined), undefined);
});
