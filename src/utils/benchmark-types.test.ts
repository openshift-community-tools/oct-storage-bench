import { test } from 'node:test';
import assert from 'node:assert/strict';
import { RadosTestMode, RadosTestResult, formatBytes, radosStddevText, toggleRadosTest } from './benchmark-types';

// seq and rand read the objects write leaves in the same run. The form allowed them
// alone (a run that can only fail), and unticking and re-ticking write moved it last.
test('RADOS tests keep the order write, seq, rand', () => {
  let tests: RadosTestMode[] = ['write', 'seq', 'rand'];
  tests = toggleRadosTest(tests, 'seq', false);
  assert.deepEqual(tests, ['write', 'rand']);
  tests = toggleRadosTest(tests, 'seq', true);
  assert.deepEqual(tests, ['write', 'seq', 'rand']);
});

test('read tests need write', () => {
  assert.deepEqual(toggleRadosTest(['write', 'seq', 'rand'], 'write', false), []);
  assert.deepEqual(toggleRadosTest([], 'rand', true), ['write', 'rand']);
  assert.deepEqual(toggleRadosTest([], 'write', true), ['write']);
});

// rados prints no stddev latency for seq and rand; it showed as 0.000 ms.
test('a missing RADOS stddev latency shows as n/a', () => {
  const base: RadosTestResult = { mode: 'seq', throughputMBs: 1, iops: 1, avgLatencyMs: 1, minLatencyMs: 1, maxLatencyMs: 1 };
  assert.equal(radosStddevText(base), 'n/a');
  assert.equal(radosStddevText({ ...base, stddevLatencyMs: 0 }), 'n/a'); // saved by older versions
  assert.equal(radosStddevText({ ...base, mode: 'write', stddevLatencyMs: 12.3456 }), '12.346 ms');
  assert.equal(radosStddevText({ ...base, mode: 'write', stddevLatencyMs: 0 }), '0.000 ms');
});

test('free space shows in MiB, GiB or TiB', () => {
  assert.equal(formatBytes(0), '0 MiB');
  assert.equal(formatBytes(512 * 1024 ** 2), '512 MiB');
  assert.equal(formatBytes(10 * 1024 ** 3), '10.0 GiB');
  assert.equal(formatBytes(2333333333333), '2.1 TiB');
});
