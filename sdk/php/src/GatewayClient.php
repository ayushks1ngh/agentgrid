<?php

declare(strict_types=1);

namespace Agentgrid;

/**
 * Agentgrid gateway server SDK for PHP 8.1+, with the curl and json extensions (ADR-061).
 *
 * Use it on your server: it holds your API key and webhook secret. The same cases as every
 * Agentgrid SDK are in sdk/conformance/vectors.json.
 */
final class GatewayClient
{
    private string $baseUrl;
    /** @var callable|null fn(string $method, string $url, array $headers, ?string $body): array{0:int,1:string} */
    private $transport;

    /**
     * @param string|null $version pin an API version, like "2026-10-31"
     * @param callable|null $transport for tests: replaces the HTTP call
     */
    public function __construct(string $baseUrl, private string $apiKey, private string $webhookSecret = '', private float $timeout = 15.0, private ?string $version = null, ?callable $transport = null)
    {
        if ($baseUrl === '') {
            throw new GatewayException('baseUrl is required', 0, 'BAD_CONFIG');
        }
        if ($apiKey === '') {
            throw new GatewayException('apiKey is required', 0, 'BAD_CONFIG');
        }
        $this->baseUrl = rtrim($baseUrl, '/');
        $this->transport = $transport;
    }

    /** "499", 499, "499.5" -> "499.00". More than two decimals is refused rather than rounded. */
    public static function toRupees(int|string $amount): string
    {
        $s = trim((string) $amount);
        if (!preg_match('/^\d+(\.\d{1,2})?$/', $s)) {
            throw new GatewayException('amount must be rupees with at most two decimals, got ' . var_export($amount, true), 0, 'BAD_AMOUNT');
        }
        [$r, $p] = array_pad(explode('.', $s, 2), 2, '');
        return $r . '.' . str_pad($p, 2, '0');
    }

    /**
     * Make an order. The same orderId and amount returns the same order, so retrying after a timeout is safe.
     * @param array<string, string>|null $metadata
     * @return array<string, mixed>
     */
    public function createOrder(string $orderId, int|string $amount, ?string $note = null, ?int $ttlSeconds = null, ?string $returnUrl = null, ?array $metadata = null): array
    {
        return $this->call('POST', '/gw/v1/orders', ['orderId' => $orderId, 'amount' => self::toRupees($amount), 'note' => $note,
            'ttlSeconds' => $ttlSeconds, 'returnUrl' => $returnUrl, 'metadata' => $metadata]);
    }

    /** @return array<string, mixed> */
    public function getOrder(string $id): array
    {
        return $this->call('GET', '/gw/v1/orders/' . rawurlencode($id));
    }

    /** @return list<array<string, mixed>> */
    public function listOrders(?string $status = null, ?int $limit = null): array
    {
        return $this->call('GET', '/gw/v1/orders' . self::query(['status' => $status, 'limit' => $limit]))['orders'];
    }

    /** @return array<string, mixed> */
    public function cancelOrder(string $id): array
    {
        return $this->call('POST', '/gw/v1/orders/' . rawurlencode($id) . '/cancel', []);
    }

    /**
     * Needs the shop's UPI PIN, used once and never stored: for a person at a dashboard, not a script.
     * @return array<string, mixed>
     */
    public function refund(string $id, string $refundId, string $pin, int|string|null $amount = null, ?string $reason = null): array
    {
        return $this->call('POST', '/gw/v1/orders/' . rawurlencode($id) . '/refunds', ['refundId' => $refundId,
            'amount' => $amount === null ? null : self::toRupees($amount), 'reason' => $reason, 'pin' => $pin]);
    }

    /** @return array<string, mixed> */
    public function createLink(string $linkId, int|string $amount, ?string $note = null, ?int $ttlSeconds = null): array
    {
        return $this->call('POST', '/gw/v1/links', ['linkId' => $linkId, 'amount' => self::toRupees($amount), 'note' => $note, 'ttlSeconds' => $ttlSeconds]);
    }

    /** @return list<array<string, mixed>> */
    public function listLinks(): array
    {
        return $this->call('GET', '/gw/v1/links')['links'];
    }

    /** @return array<string, mixed> */
    public function cancelLink(string $id): array
    {
        return $this->call('POST', '/gw/v1/links/' . rawurlencode($id) . '/cancel', []);
    }

    /** @return list<array<string, mixed>> */
    public function listWebhooks(?string $status = null): array
    {
        return $this->call('GET', '/gw/v1/webhooks' . self::query(['status' => $status]))['webhooks'];
    }

    /** @return array<string, mixed> */
    public function resendWebhook(string $orderId, string $deliveryId): array
    {
        return $this->call('POST', '/gw/v1/orders/' . rawurlencode($orderId) . '/webhooks/' . rawurlencode($deliveryId) . '/resend', []);
    }

    /** @return array<string, mixed> */
    public function testWebhook(): array
    {
        return $this->call('POST', '/gw/v1/webhooks/test', []);
    }

    /** @return list<array<string, mixed>> */
    public function listKeys(): array
    {
        return $this->call('GET', '/gw/v1/keys')['keys'];
    }

    /** @return array<string, mixed> */
    public function rotateKey(?int $graceHours = null): array
    {
        return $this->call('POST', '/gw/v1/keys/rotate', ['graceHours' => $graceHours]);
    }

    /**
     * Check a webhook and return the event. Pass the RAW body and the request headers.
     * Throws with code BAD_SIGNATURE, STALE or BAD_CONFIG. A valid signature proves who sent it, not
     * that money arrived: confirm with getOrder before you ship, and deduplicate on deliveryId.
     * @param array<string, string|list<string>> $headers
     * @return array<string, mixed>
     */
    public function verifyWebhook(string $rawBody, array $headers, int $toleranceSeconds = 300, ?float $now = null): array
    {
        if ($this->webhookSecret === '') {
            throw new GatewayException('webhookSecret is required to verify webhooks', 0, 'BAD_CONFIG');
        }
        $h = [];
        foreach ($headers as $k => $v) {
            $h[strtolower((string) $k)] = is_array($v) ? (string) ($v[0] ?? '') : (string) $v;
        }
        $sig = $h['x-gateway-signature-v2'] ?? '';
        $ts = $h['x-gateway-timestamp'] ?? '';
        if ($sig === '' || $ts === '') {
            throw new GatewayException('missing signature headers', 0, 'BAD_SIGNATURE');
        }
        $want = hash_hmac('sha256', $ts . '.' . $rawBody, $this->webhookSecret, true);
        $got = (strlen($sig) % 2 === 0 && ctype_xdigit($sig)) ? hex2bin($sig) : false;
        if ($got === false || !hash_equals($want, $got)) {
            throw new GatewayException('signature does not match', 0, 'BAD_SIGNATURE');
        }
        if (!is_numeric($ts)) {
            throw new GatewayException('the webhook timestamp is not a number', 0, 'BAD_SIGNATURE');
        }
        if (abs(($now ?? microtime(true)) - (float) $ts) > $toleranceSeconds) {
            throw new GatewayException('the webhook timestamp is too old or too new', 0, 'STALE');
        }
        $event = json_decode($rawBody, true);
        if (!is_array($event)) {
            throw new GatewayException('the webhook body is not JSON', 0, 'BAD_SIGNATURE');
        }
        return $event;
    }

    /** @param array<string, mixed> $params */
    private static function query(array $params): string
    {
        $q = http_build_query(array_filter($params, fn ($v) => $v !== null), '', '&', PHP_QUERY_RFC3986);
        return $q === '' ? '' : '?' . $q;
    }

    /**
     * @param array<string, mixed>|null $body fields left null are not sent
     * @return array<string, mixed>
     */
    private function call(string $method, string $path, ?array $body = null): array
    {
        $data = null;
        if ($body !== null) {
            $set = array_filter($body, fn ($v) => $v !== null);
            $data = json_encode($set === [] ? new \stdClass() : $set, JSON_UNESCAPED_SLASHES | JSON_UNESCAPED_UNICODE | JSON_THROW_ON_ERROR);
        }
        $headers = ['Authorization: Bearer ' . $this->apiKey, 'Accept: application/json'];
        if ($data !== null) {
            $headers[] = 'Content-Type: application/json';
        }
        if ($this->version !== null) {
            $headers[] = 'OpenUPI-Version: ' . $this->version;
        }
        [$status, $raw] = $this->transport !== null
            ? ($this->transport)($method, $this->baseUrl . $path, $headers, $data)
            : $this->send($method, $this->baseUrl . $path, $headers, $data);
        $json = $raw === '' ? [] : json_decode($raw, true);
        if ($status < 200 || $status > 299) {
            $j = is_array($json) ? $json : null;
            throw new GatewayException((string) ($j['error'] ?? 'request failed'), $status, (string) ($j['code'] ?? ''), $j);
        }
        return is_array($json) ? $json : [];
    }

    /**
     * @param list<string> $headers
     * @return array{0:int,1:string}
     */
    private function send(string $method, string $url, array $headers, ?string $data): array
    {
        $c = curl_init($url);
        curl_setopt_array($c, [CURLOPT_CUSTOMREQUEST => $method, CURLOPT_HTTPHEADER => $headers, CURLOPT_RETURNTRANSFER => true,
            CURLOPT_TIMEOUT_MS => (int) ($this->timeout * 1000), CURLOPT_FOLLOWLOCATION => false]);
        if ($data !== null) {
            curl_setopt($c, CURLOPT_POSTFIELDS, $data);
        }
        $raw = curl_exec($c);
        if ($raw === false) {
            $why = curl_error($c);
            curl_close($c);
            throw new GatewayException('could not reach the gateway: ' . $why, 0, 'NETWORK');
        }
        $status = (int) curl_getinfo($c, CURLINFO_RESPONSE_CODE);
        curl_close($c);
        return [$status, (string) $raw];
    }
}
