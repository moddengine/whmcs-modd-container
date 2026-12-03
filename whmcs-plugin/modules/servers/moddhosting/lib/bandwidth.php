<?php

declare(strict_types=1);

use WHMCS\Database\Capsule;

/** @param array<string, mixed> $snapshot */
function moddhosting_import_bandwidth(int $serverId, array $snapshot, int $now): void
{
    $collectedAt = $snapshot['collected_at'] ?? null;
    $date = $snapshot['date'] ?? null;
    $timezone = $snapshot['timezone'] ?? null;
    $services = $snapshot['services'] ?? null;
    if (!is_string($collectedAt)
        || preg_match('/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?Z$/D', $collectedAt) !== 1
        || !is_string($date) || !is_string($timezone)
        || !is_array($services) || !array_is_list($services)) {
        throw new \UnexpectedValueException('Controller returned an invalid bandwidth snapshot.');
    }
    $timestamp = strtotime($collectedAt);
    if ($timestamp === false || abs($now - $timestamp) > 300) {
        throw new \UnexpectedValueException('Controller returned a stale bandwidth snapshot.');
    }
    $zone = new \DateTimeZone($timezone);
    $localDate = static fn(int $time): string => (new \DateTimeImmutable('@' . $time))->setTimezone($zone)->format('Y-m-d');
    if ($localDate($now) !== $date || $localDate($timestamp) !== $date) {
        throw new \UnexpectedValueException('Controller returned bandwidth for a different date.');
    }

    $usage = [];
    foreach ($services as $service) {
        $id = $service['service_id'] ?? null;
        $bytes = $service['month_to_date']['download_bytes'] ?? null;
        if (!is_string($id) || preg_match('/^whmcs-([1-9][0-9]*)$/D', $id, $matches) !== 1
            || !is_int($bytes) || $bytes < 0) {
            throw new \UnexpectedValueException('Controller returned an invalid bandwidth service total.');
        }
        $serviceId = (int) $matches[1];
        if ((string) $serviceId !== $matches[1] || isset($usage[$serviceId])) {
            throw new \UnexpectedValueException('Controller returned an invalid bandwidth service ID.');
        }
        $usage[$serviceId] = intdiv($bytes, 1048576);
    }

    if ($usage === []) {
        return;
    }
    $lastUpdate = date('Y-m-d H:i:s', $timestamp);
    $connection = Capsule::connection();
    $connection->transaction(static function () use ($connection, $serverId, $usage, $lastUpdate): void {
        foreach (array_chunk($usage, 500, true) as $chunk) {
            $cases = implode(' ', array_fill(0, count($chunk), 'WHEN ? THEN ?'));
            $ids = implode(', ', array_fill(0, count($chunk), '?'));
            $bindings = [];
            foreach ($chunk as $id => $megabytes) {
                $bindings[] = $id;
                $bindings[] = $megabytes;
            }
            $connection->update(
                "UPDATE tblhosting SET bwusage = CASE id $cases END, lastupdate = ? WHERE server = ? AND id IN ($ids)",
                [...$bindings, $lastUpdate, $serverId, ...array_keys($chunk)],
            );
        }
    });
}
