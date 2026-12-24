<?php
// A stand-in gateway for the conformance test: it records each request and answers like the gateway.
$file = getenv('OPENUPI_STUB_LOG');
file_put_contents($file, json_encode(['method' => $_SERVER['REQUEST_METHOD'], 'path' => $_SERVER['REQUEST_URI'],
    'auth' => $_SERVER['HTTP_AUTHORIZATION'] ?? '', 'body' => file_get_contents('php://input')]) . "\n", FILE_APPEND);
header('Content-Type: application/json');
if (str_starts_with($_SERVER['REQUEST_URI'], '/fail')) {
    http_response_code(409);
    echo json_encode(['error' => 'nope', 'code' => 'ORDER_AMOUNT_MISMATCH']);
    return;
}
echo json_encode(['orders' => [], 'links' => [], 'keys' => [], 'webhooks' => []]);
