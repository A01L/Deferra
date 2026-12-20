<?php
// Example endpoint that Deferra calls. Checks the signature, then does the work.
require __DIR__ . '/Deferra.php';

$secret = 'SIGNING_SECRET_FROM_/etc/deferra/deferra.conf';
$raw = file_get_contents('php://input');
$ts = $_SERVER['HTTP_X_DEFERRA_TIMESTAMP'] ?? '';
$sig = $_SERVER['HTTP_X_DEFERRA_SIGNATURE'] ?? '';
// For GET jobs the payload arrives as query parameters; the signature is over the original JSON payload.

if (!Deferra::verify($secret, $ts, $raw, $sig)) {
    http_response_code(401);
    exit('bad signature');
}
$jobId = $_SERVER['HTTP_X_DEFERRA_JOB_ID'] ?? '';
$data = json_decode($raw, true);
// ... your logic: send the reminder, close the order, etc.
http_response_code(200);
echo 'ok';
