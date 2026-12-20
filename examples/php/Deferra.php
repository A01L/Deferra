<?php
/**
 * Minimal PHP client for Deferra (no dependencies, needs ext-curl).
 *
 *   $d = new Deferra('http://127.0.0.1:7979', 'TOKEN');   // token: sudo deferra token
 *   $job = $d->schedule('https://example.com/hook', '+10 minutes', ['order' => 42]);
 *   echo $job['id'];
 *   $d->get($job['id']);        // status and delivery history
 *   $d->reschedule($job['id'], '2026-12-25 12:00');
 *   $d->cancel($job['id']);
 */
final class Deferra
{
    public function __construct(
        private string $baseUrl = 'http://127.0.0.1:7979',
        private string $token = '',
        private int $timeout = 5
    ) {}

    /**
     * @param string|int|\DateTimeInterface $when  DateTime, unix seconds, "2026-12-21 10:00", "+10 minutes"
     * @param array|null $payload JSON body (for GET it becomes the query string)
     * @param array $options method, headers, key, name, tags, timeout, max_attempts, retry_on_5xx
     */
    public function schedule(string $url, $when, ?array $payload = null, array $options = []): array
    {
        $body = ['url' => $url, 'run_at' => self::time($when)] + $options;
        if ($payload !== null) {
            $body['payload'] = (object) $payload;
        }
        return $this->call('POST', '/v1/jobs', $body)['job'];
    }

    /** Recurring job by cron expression, e.g. "0 9 * * MON-FRI". */
    public function cron(string $url, string $expr, ?array $payload = null, array $options = []): array
    {
        $body = ['url' => $url, 'cron' => $expr] + $options;
        if ($payload !== null) {
            $body['payload'] = (object) $payload;
        }
        return $this->call('POST', '/v1/jobs', $body)['job'];
    }

    public function get(string $id): array
    {
        return $this->call('GET', '/v1/jobs/' . rawurlencode($id))['job'];
    }

    /** @param array $changes any of url, method, run_at, delay, payload, headers, cron ... */
    public function edit(string $id, array $changes): array
    {
        return $this->call('PATCH', '/v1/jobs/' . rawurlencode($id), $changes)['job'];
    }

    public function reschedule(string $id, $when): array
    {
        return $this->edit($id, ['run_at' => self::time($when)]);
    }

    public function cancel(string $id): array
    {
        return $this->call('DELETE', '/v1/jobs/' . rawurlencode($id))['job'];
    }

    public function runNow(string $id): array
    {
        return $this->call('POST', '/v1/jobs/' . rawurlencode($id) . '/run')['job'];
    }

    /** @param array $filter status, tag, limit, offset */
    public function list(array $filter = []): array
    {
        return $this->call('GET', '/v1/jobs?' . http_build_query($filter));
    }

    public function stats(): array
    {
        return $this->call('GET', '/v1/stats');
    }

    /** Check X-Deferra-Signature on the receiving side. */
    public static function verify(string $secret, string $timestamp, string $rawBody, string $signature, int $maxAge = 300): bool
    {
        if (abs(time() - (int) $timestamp) > $maxAge) {
            return false;
        }
        $expected = 'sha256=' . hash_hmac('sha256', $timestamp . '.' . $rawBody, $secret);
        return hash_equals($expected, $signature);
    }

    private static function time($when): string
    {
        if ($when instanceof \DateTimeInterface) {
            return $when->format(\DateTimeInterface::RFC3339);
        }
        if (is_int($when)) {
            return (string) $when;
        }
        $ts = strtotime($when);
        if ($ts === false) {
            throw new \InvalidArgumentException("Cannot parse time: $when");
        }
        return date(\DateTimeInterface::RFC3339, $ts);
    }

    private function call(string $method, string $path, ?array $body = null): array
    {
        $ch = curl_init(rtrim($this->baseUrl, '/') . $path);
        $headers = ['Accept: application/json'];
        if ($this->token !== '') {
            $headers[] = 'Authorization: Bearer ' . $this->token;
        }
        if ($body !== null) {
            $headers[] = 'Content-Type: application/json';
            curl_setopt($ch, CURLOPT_POSTFIELDS, json_encode($body, JSON_UNESCAPED_UNICODE | JSON_UNESCAPED_SLASHES));
        }
        curl_setopt_array($ch, [
            CURLOPT_CUSTOMREQUEST => $method,
            CURLOPT_HTTPHEADER => $headers,
            CURLOPT_RETURNTRANSFER => true,
            CURLOPT_TIMEOUT => $this->timeout,
        ]);
        $raw = curl_exec($ch);
        if ($raw === false) {
            $err = curl_error($ch);
            curl_close($ch);
            throw new \RuntimeException("Deferra is not reachable: $err");
        }
        $code = curl_getinfo($ch, CURLINFO_HTTP_CODE);
        curl_close($ch);
        $data = json_decode($raw, true) ?? [];
        if ($code >= 400) {
            throw new \RuntimeException('Deferra: ' . ($data['error'] ?? $raw), $code);
        }
        return $data;
    }
}
