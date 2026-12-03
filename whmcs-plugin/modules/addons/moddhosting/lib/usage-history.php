<?php

declare(strict_types=1);

use WHMCS\Database\Capsule;
use WHMCS\UsageBilling\Contracts\Metrics\MetricInterface;

function moddhosting_usage_month(mixed $input, DateTimeImmutable $default): DateTimeImmutable
{
    if ($input === null || $input === '') {
        return $default;
    }
    if (!is_string($input) || preg_match('/^(?!0000)[0-9]{4}-(0[1-9]|1[0-2])$/D', $input) !== 1) {
        throw new \InvalidArgumentException('Enter months in YYYY-MM format.');
    }
    return new DateTimeImmutable($input . '-01T00:00:00Z');
}

/** @return array<string, array{emails_sent?: int, storage_used?: int, bandwidth_used?: int}> */
function moddhosting_usage_history(int $serviceId, DateTimeImmutable $from, DateTimeImmutable $to): array
{
    $connection = Capsule::connection();
    $service = $connection->selectOne(
        "SELECT h.server, h.domain, h.created_at, h.regdate
        FROM tblhosting h JOIN tblproducts p ON p.id = h.packageid
        WHERE h.id = ? AND p.servertype = 'moddhosting'",
        [$serviceId],
    );
    if ($service === null) {
        throw new \InvalidArgumentException('Modd Hosting service not found.');
    }
    $domain = (string) $service->domain;
    $server = (int) $service->server;
    if ($domain === '' || $server < 1) {
        return [];
    }

    $created = (string) $service->created_at;
    if ($created === '' || $created === '0000-00-00 00:00:00') {
        if ($service->regdate === '' || $service->regdate === '0000-00-00') {
            return [];
        }
        $created = (string) $service->regdate . ' 00:00:00';
    }

    $readings = $connection->select(
        "SELECT s.metric, s.value, s.measured_at
        FROM tblserver_tenants t JOIN tbltenant_stats s ON s.tenant_id = t.id
        WHERE t.server_id = ? AND t.tenant = ?
          AND s.type = ? AND s.metric IN ('emails_sent', 'storage_used', 'bandwidth_used')
          AND s.measured_at >= ? AND s.measured_at < ? AND s.created_at >= ?
          AND NOT EXISTS (
            SELECT 1 FROM tblhosting h WHERE h.server = ? AND h.domain = ? AND h.id <> ?
          )
        ORDER BY s.measured_at DESC, s.updated_at DESC, s.id DESC",
        [
            $server, $domain, MetricInterface::TYPE_PERIOD_MONTH,
            $from->getTimestamp(), $to->modify('+1 month')->getTimestamp(), $created,
            $server, $domain, $serviceId,
        ],
    );

    $periods = [];
    foreach ($readings as $reading) {
        $month = gmdate('Y-m', (int) $reading->measured_at);
        $periods[$month][$reading->metric] ??= (int) $reading->value;
    }
    return $periods;
}

/** @param array<string, mixed> $vars */
function moddhosting_usage_page(array $vars): void
{
    $id = moddhosting_valid_id(is_string($_GET['id'] ?? null) ? $_GET['id'] : '');
    $currentMonths = [gmdate('Y-m'), date('Y-m')];
    $current = new DateTimeImmutable(max($currentMonths) . '-01T00:00:00Z');
    $to = moddhosting_usage_month($_GET['to'] ?? null, $current);
    $from = moddhosting_usage_month($_GET['from'] ?? null, $to->modify('-11 months'));
    if ($from > $to) {
        throw new \InvalidArgumentException('The start month must be on or before the end month.');
    }

    $periods = moddhosting_usage_history((int) substr($id, 6), $from, $to);
    $serviceUrl = $vars['modulelink'] . '&page=service&id=' . rawurlencode($id);
    echo '<h2>Usage history for ' . moddhosting_h($id) . '</h2>'
        . '<p><a href="' . moddhosting_h($serviceUrl) . '">Service details</a></p>'
        . '<form method="get" class="form-inline">'
        . '<input type="hidden" name="module" value="moddhosting">'
        . '<input type="hidden" name="page" value="usage">'
        . '<input type="hidden" name="id" value="' . moddhosting_h($id) . '">'
        . '<label for="usage-from">From month</label> '
        . '<input type="month" id="usage-from" name="from" class="form-control" value="' . $from->format('Y-m') . '"> '
        . '<label for="usage-to">To month</label> '
        . '<input type="month" id="usage-to" name="to" class="form-control" value="' . $to->format('Y-m') . '"> '
        . '<button class="btn btn-default" type="submit">Show usage</button>'
        . '</form>';

    if ($periods === []) {
        echo '<p>No usage readings are available for the selected months.</p>';
        return;
    }

    echo '<div class="table-responsive"><table class="table table-striped">'
        . '<thead><tr><th scope="col">Month</th><th scope="col">Emails Sent</th><th scope="col">Storage Used</th><th scope="col">Bandwidth Used</th></tr></thead><tbody>';
    foreach ($periods as $month => $metrics) {
        $monthDate = new DateTimeImmutable($month . '-01T00:00:00Z');
        $label = $monthDate->format('F Y');
        if (in_array($month, $currentMonths, true)) {
            $label .= ' (in progress)';
        }
        $emails = isset($metrics['emails_sent']) ? number_format($metrics['emails_sent']) : '—';
        echo '<tr><th scope="row">' . $label . '</th><td>' . $emails . '</td><td>'
            . moddhosting_usage_bytes($metrics['storage_used'] ?? null) . '</td><td>'
            . moddhosting_usage_bytes($metrics['bandwidth_used'] ?? null) . '</td></tr>';
    }
    echo '</tbody></table></div><p>Each month shows its latest saved reading for each metric. A dash indicates a missing reading.</p>';
}

function moddhosting_usage_bytes(?int $bytes): string
{
    if ($bytes === null) {
        return '—';
    }
    $label = number_format($bytes) . ' bytes';
    if ($bytes >= 1073741824) {
        return '<span title="' . $label . '">' . number_format($bytes / 1073741824, 2) . ' GiB</span>';
    }
    return $label;
}
