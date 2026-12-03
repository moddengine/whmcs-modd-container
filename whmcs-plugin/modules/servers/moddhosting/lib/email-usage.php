<?php

declare(strict_types=1);

use WHMCS\Database\Capsule;

/**
 * @param list<int> $serviceIds
 * @return array<int, int>
 */
function moddhosting_email_usage(array $serviceIds): array
{
    if ($serviceIds === []) {
        return [];
    }
    $month = gmdate('Y-m');
    $counts = [];
    foreach (Capsule::table('mod_moddhosting_services')->whereIn('service_id', $serviceIds)->get() as $service) {
        if (($service->email_usage_month ?? null) === $month && isset($service->emails_sent)) {
            $counts[(int) $service->service_id] = (int) $service->emails_sent;
        }
    }
    return $counts;
}
