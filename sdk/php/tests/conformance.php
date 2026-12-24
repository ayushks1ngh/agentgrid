<?php
// The shared cases (sdk/conformance/vectors.json) against this SDK, over real HTTP to a stub
// gateway started with PHP's own server. Run: php sdk/php/tests/conformance.php
declare(strict_types=1);

require __DIR__ . '/../src/GatewayException.php';
require __DIR__ . '/../src/GatewayClient.php';

use Agentgrid\GatewayClient;
use Agentgrid\GatewayException;

$V = json_decode(file_get_contents(__DIR__ . '/../../conformance/vectors.json'), true, flags: JSON_THROW_ON_ERROR);
$failed = 0;
$check = function (bool $ok, string $what) use (&$failed): void {
    if (!$ok) {
        $failed++;
        fwrite(STDERR, "FAIL: $what\n");
    }
};

// Amounts.
foreach ($V['rupees']['ok'] as [$given, $want]) {
    $check(GatewayClient::toRupees($given) === $want, "toRupees($given)");
}
foreach ($V['rupees']['bad'] as $bad) {
    try {
        GatewayClient::toRupees($bad);
        $check(false, "toRupees('$bad') should be refused");
    } catch (GatewayException $e) {
        $check($e->errorCode === 'BAD_AMOUNT', "toRupees('$bad') code");
    }
}

// Requests, over HTTP.
$log = tempnam(sys_get_temp_dir(), 'agentgrid');
$sock = stream_socket_server('tcp://127.0.0.1:0');
$port = (int) substr(strrchr(stream_socket_get_name($sock, false), ':'), 1);
fclose($sock);
$srv = proc_open([PHP_BINARY, '-S', "127.0.0.1:$port", __DIR__ . '/stub.php'], [1 => ['file', '/dev/null', 'w'], 2 => ['file', '/dev/null', 'w']], $pipes, null, ['OPENUPI_STUB_LOG' => $log]);
for ($i = 0; $i < 50 && !@fsockopen('127.0.0.1', $port); $i++) {
    usleep(100000);
}
try {
    $gw = new GatewayClient("http://127.0.0.1:$port", 'k', $V['webhooks']['secret']);
    foreach ($V['requests'] as $c) {
        $a = $c['args'];
        file_put_contents($log, '');
        match ($c['call']) {
            'createOrder' => $gw->createOrder($a['orderId'], $a['amount'], $a['note'] ?? null),
            'getOrder' => $gw->getOrder($a['id']),
            'listOrders' => $gw->listOrders($a['status'] ?? null, $a['limit'] ?? null),
            'cancelOrder' => $gw->cancelOrder($a['id']),
            'refund' => $gw->refund($a['id'], $a['refundId'], $a['pin'], $a['amount'] ?? null),
            'createLink' => $gw->createLink($a['linkId'], $a['amount']),
            'cancelLink' => $gw->cancelLink($a['id']),
            'resendWebhook' => $gw->resendWebhook($a['orderId'], $a['deliveryId']),
            'rotateKey' => $gw->rotateKey($a['graceHours'] ?? null),
        };
        $seen = json_decode(trim(file_get_contents($log)), true);
        $check($seen['method'] === $c['method'], "{$c['call']} method");
        $check($seen['path'] === $c['path'], "{$c['call']} path: {$seen['path']}");
        $check($seen['auth'] === 'Bearer k', "{$c['call']} key");
        if (array_key_exists('body', $c)) {
            $check(json_decode($seen['body'], true) == $c['body'] && str_starts_with($seen['body'], '{'), "{$c['call']} body: {$seen['body']}");
        } else {
            $check($seen['body'] === '', "{$c['call']} sends no body");
        }
    }
    // A refusal carries the gateway's code.
    try {
        (new GatewayClient("http://127.0.0.1:$port/fail", 'k'))->getOrder('x');
        $check(false, 'a 409 should throw');
    } catch (GatewayException $e) {
        $check($e->status === 409 && $e->errorCode === 'ORDER_AMOUNT_MISMATCH' && $e->getMessage() === 'nope', 'the refusal');
    }
} finally {
    proc_terminate($srv);
    proc_close($srv);
    @unlink($log);
}

// Nothing listening is a network error, not a crash.
try {
    (new GatewayClient("http://127.0.0.1:$port", 'k', timeout: 2.0))->getOrder('x');
    $check(false, 'a closed port should throw');
} catch (GatewayException $e) {
    $check($e->errorCode === 'NETWORK', 'a closed port is NETWORK');
}

// Webhooks.
$gw = new GatewayClient('http://x', 'k', $V['webhooks']['secret']);
foreach ($V['webhooks']['cases'] as $c) {
    $headers = ['X-Gateway-Signature-V2' => $c['signature'], 'X-Gateway-Timestamp' => $c['timestamp']];
    try {
        $event = $gw->verifyWebhook($c['body'], $headers, now: (float) $c['now']);
        $check(!empty($c['ok']) && $event['event'] === 'order.paid', "webhook {$c['name']}");
    } catch (GatewayException $e) {
        $check(($c['error'] ?? '') === $e->errorCode, "webhook {$c['name']}: got {$e->errorCode}");
    }
}
try {
    (new GatewayClient('http://x', 'k'))->verifyWebhook('{}', []);
    $check(false, 'no secret should throw');
} catch (GatewayException $e) {
    $check($e->errorCode === 'BAD_CONFIG', 'no secret is BAD_CONFIG');
}

$n = count($V['rupees']['ok']) + count($V['rupees']['bad']) + count($V['requests']) + count($V['webhooks']['cases']);
if ($failed > 0) {
    fwrite(STDERR, "$failed check(s) failed\n");
    exit(1);
}
echo "PHP SDK: all $n shared cases pass\n";
