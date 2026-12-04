<?php

declare(strict_types=1);

use WHMCS\Database\Capsule;

/** @param array<string, mixed> $vars */
function moddhosting_account_info_endpoint(array $vars): never
{
    header('Cache-Control: private, no-store');
    header('Content-Type: application/json');
    if (($_SERVER['REQUEST_METHOD'] ?? '') !== 'GET') {
        header('Allow: GET');
        moddhosting_account_info_response(405, ['error' => 'method_not_allowed']);
    }
    $secret = (string) ($vars['accountInfoSecret'] ?? '');
    $provided = (string) ($_SERVER['HTTP_X_MODD_ACCOUNT_AUTH'] ?? '');
    if (strlen($secret) < 32 || !hash_equals($secret, $provided)) {
        moddhosting_account_info_response(403, ['error' => 'forbidden']);
    }

    $input = $_GET['serviceId'] ?? null;
    $serviceID = is_string($input) ? filter_var($input, FILTER_VALIDATE_INT, [
        'options' => ['min_range' => 1, 'max_range' => 4294967295],
    ]) : false;
    if ($serviceID === false) {
        moddhosting_account_info_response(400, ['error' => 'invalid_service_id']);
    }
    try {
        $account = moddhosting_account_info($serviceID);
        if ($account === null) {
            moddhosting_account_info_response(404, ['error' => 'service_not_found']);
        }
        moddhosting_account_info_response(200, $account);
    } catch (\Throwable) {
        moddhosting_account_info_response(502, ['error' => 'account_unavailable']);
    }
}

/** @param array<string, mixed> $body */
function moddhosting_account_info_response(int $status, array $body): never
{
    $json = json_encode($body, JSON_THROW_ON_ERROR | JSON_INVALID_UTF8_SUBSTITUTE);
    http_response_code($status);
    echo $json;
    exit;
}

/** @return array<string, mixed>|null */
function moddhosting_account_info(int $serviceID): ?array
{
    $service = Capsule::table('tblhosting')->where('id', $serviceID)->select(
        'userid', 'packageid', 'domain', 'nextduedate', 'diskusage', 'disklimit', 'lastupdate',
    )->first();
    if (!$service || (int) $service->userid < 1) {
        return null;
    }

    $usage = moddhosting_account_usage($serviceID, new DateTimeImmutable('now', new DateTimeZone('UTC')));
    $usedBytes = $usage['storageUsedBytes'];
    if ($usedBytes === null) {
        $used = (int) $service->diskusage;
        $usedBytes = $used > 0 || ((int) $service->disklimit > 0 && moddhosting_account_date((string) $service->lastupdate) !== null)
            ? $used * 1048576
            : null;

        $id = 'whmcs-' . $serviceID;
        try {
            $status = moddhosting_addon_client_for_id($id, 5)->request('GET', '/v1/services/' . $id);
            $bytes = $status['dataset_used_bytes'] ?? null;
            if (($status['id'] ?? null) === $id && ($status['dataset_exists'] ?? null) === true && is_int($bytes) && $bytes >= 0) {
                $usedBytes = $bytes;
            }
        } catch (\RuntimeException | \InvalidArgumentException) {
            // Billing and domain details are still available when a controller is offline.
        }
    }

    $health = null;
    $healthFile = dirname(__DIR__, 2) . '/modd_health/lib/Core.php';
    if (is_file($healthFile)) {
        require_once $healthFile;
        $serviceStatus = ['ModdHealth\\Core', 'serviceStatus'];
        $status = is_callable($serviceStatus) ? $serviceStatus($serviceID) : null;
        if ($status !== null) {
            $health = [
                'status' => match ($status['health']) {
                    'UP' => 'passed',
                    'Pending first check' => 'pending',
                    default => 'failed',
                },
                'message' => $status['health'],
            ];
        }
    }

    $domains = [];
    foreach (Capsule::table('tbldomains')->where('userid', (int) $service->userid)
        ->orderBy('domain')->orderBy('id')->select('domain', 'expirydate', 'status')->get() as $domain) {
        $domains[] = [
            'name' => (string) $domain->domain,
            'expiryDate' => moddhosting_account_date((string) $domain->expirydate),
            'status' => (string) $domain->status,
        ];
    }
    return [
        'service' => [
            'id' => $serviceID,
            'domain' => (string) $service->domain,
            'nextDueDate' => moddhosting_account_date((string) $service->nextduedate),
            'storageUsedBytes' => $usedBytes,
            'storageLimitBytes' => moddhosting_account_storage_limit((int) $service->packageid),
            'bandwidthUsedBytes' => $usage['bandwidthUsedBytes'],
            'bandwidthMonth' => $usage['bandwidthMonth'],
            'emailsSent' => $usage['emailsSent'],
            'health' => $health,
        ],
        'domains' => $domains,
    ];
}

function moddhosting_account_storage_limit(int $productID): ?int
{
    $included = Capsule::table('tblusage_items')
        ->where('rel_type', 'Product')
        ->where('rel_id', $productID)
        ->where('module_type', 'servers')
        ->where('module', 'moddhosting')
        ->where('metric', 'storage_used')
        ->whereNull('deleted_at')
        ->orderBy('id', 'desc')
        ->value('included');
    if (!is_numeric($included) || $included < 0) {
        return null;
    }

    $bytes = round((float) $included * 1048576);
    return $bytes < PHP_INT_MAX ? (int) $bytes : null;
}

/** @return array{storageUsedBytes: ?int, bandwidthUsedBytes: ?int, bandwidthMonth: ?string, emailsSent: ?int} */
function moddhosting_account_usage(int $serviceID, DateTimeImmutable $now): array
{
    $now = $now->setTimezone(new DateTimeZone('UTC'));
    $month = $now->format('Y-m');
    // The controller's bandwidth month can roll over before or after the UTC month.
    $from = $now->modify('-1 day')->modify('first day of this month')->setTime(0, 0);
    $to = $now->modify('+1 day')->modify('first day of this month')->setTime(0, 0);
    try {
        $readings = moddhosting_usage_history($serviceID, $from, $to);
    } catch (\RuntimeException | \InvalidArgumentException) {
        $readings = [];
    }

    $bandwidth = null;
    $bandwidthMonth = null;
    foreach ($readings as $period => $metrics) {
        if (isset($metrics['bandwidth_used'])) {
            $bandwidth = $metrics['bandwidth_used'];
            $bandwidthMonth = $period;
            break;
        }
    }

    $storage = $readings[$month]['storage_used'] ?? null;
    return [
        'storageUsedBytes' => $storage === null ? null : (int) round($storage * 1048576),
        'bandwidthUsedBytes' => $bandwidth === null ? null : (int) round($bandwidth * 1048576),
        'bandwidthMonth' => $bandwidthMonth,
        'emailsSent' => $readings[$month]['emails_sent'] ?? null,
    ];
}

function moddhosting_account_date(string $value): ?string
{
    $date = substr($value, 0, 10);
    return $date === '' || $date === '0000-00-00' ? null : $date;
}
