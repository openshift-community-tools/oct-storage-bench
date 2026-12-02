/**
 * Response handling for the runner API, kept free of console imports so it can be
 * unit-tested with Node (src/utils/http.test.ts).
 *
 * consoleFetch rejects a failed response itself (the SDK requires the console's
 * appFetch to), with an HttpError whose message is the API's error text and whose
 * `code` is the HTTP status. So only successful responses reach readResponse.
 */

/** The JSON body of a successful response, or undefined when it is empty (204). */
export async function readResponse<T>(resp: Response): Promise<T> {
  const text = await resp.text();
  return (text ? JSON.parse(text) : undefined) as T;
}

/** The text to show for a caught error. */
export function errorText(err: unknown): string {
  if (err instanceof Error && err.message) return err.message;
  return String(err);
}

/** The HTTP status of a failed API call (consoleFetch's HttpError.code), if known. */
export function errorStatus(err: unknown): number | undefined {
  const code = (err as { code?: unknown } | null | undefined)?.code;
  return typeof code === 'number' ? code : undefined;
}
