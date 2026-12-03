<?php

declare(strict_types=1);

namespace ModdHosting;

use DateTimeImmutable;
use WHMCS\Database\Capsule;
use WHMCS\UsageBilling\Contracts\Metrics\MetricInterface;
use WHMCS\UsageBilling\Contracts\Metrics\ProviderInterface;
use WHMCS\UsageBilling\Metrics\Metric;
use WHMCS\UsageBilling\Metrics\Units\MegaBytes;
use WHMCS\UsageBilling\Metrics\Units\WholeNumber;
use WHMCS\UsageBilling\Metrics\Usage;

final class UsageMetricsProvider implements ProviderInterface
{
    /** @param array<string, mixed> $params */
    public function __construct(private readonly array $params)
    {
    }

    /** @return array<string, MetricInterface> */
    public function metrics(): array
    {
        return [
            'emails_sent' => new Metric('emails_sent', 'Emails Sent', MetricInterface::TYPE_PERIOD_MONTH, new WholeNumber('Emails')),
            'storage_used' => new Metric('storage_used', 'Storage Used', MetricInterface::TYPE_PERIOD_MONTH, new MegaBytes()),
            'bandwidth_used' => new Metric('bandwidth_used', 'Bandwidth Used', MetricInterface::TYPE_PERIOD_MONTH, new MegaBytes()),
        ];
    }

    /** @return array<string, array<string, MetricInterface>> */
    public function usage(): array
    {
        return $this->collect();
    }

    /** @return array<string, MetricInterface> */
    public function tenantUsage(mixed $tenant): array
    {
        return is_string($tenant) && $tenant !== '' ? ($this->collect($tenant)[$tenant] ?? []) : [];
    }

    /** @return array<string, array<string, MetricInterface>> */
    private function collect(?string $tenant = null): array
    {
        $tenants = $this->tenants($tenant);
        if ($tenants === [] || ($tenant !== null && !isset($tenants[$tenant]))) {
            return [];
        }

        $storage = $this->storage($tenant === null ? null : $tenants[$tenant]);
        $bandwidth = $this->bandwidth();
        $relay = $this->emailRelay();
        $usage = [];
        foreach ($tenants as $domain => $id) {
            $metrics = $this->metrics();
            if (isset($storage[$id])) {
                $usage[$domain]['storage_used'] = $metrics['storage_used']->withUsage($storage[$id]);
            }
            if (isset($bandwidth['downloads'][$id])) {
                $usage[$domain]['bandwidth_used'] = $metrics['bandwidth_used']->withUsage(
                    $this->monthlyUsage($bandwidth['downloads'][$id] / 1048576, $bandwidth['collected_at'], $bandwidth['month']),
                );
            }
            if ($relay === null) {
                continue;
            }

            try {
                $email = $this->emailUsage($relay, $id);
                if ($email !== null) {
                    $usage[$domain]['emails_sent'] = $metrics['emails_sent']->withUsage($email);
                }
            } catch (ApiException $error) {
                \logModuleCall('moddhosting', 'Email usage request failed', ['service_id' => $id], ['http_status' => $error->status]);
                if (in_array($error->status, [0, 401, 403, 404, 405, 502, 503, 504], true)) {
                    $relay = null;
                }
            }
        }
        return $usage;
    }

    /** @return array<string, int> */
    private function tenants(?string $tenant): array
    {
        $serverId = (int) ($this->params['serverid'] ?? 0);
        if ($serverId < 1) {
            return [];
        }

        $services = Capsule::table('tblhosting')
            ->join('tblproducts', 'tblproducts.id', '=', 'tblhosting.packageid')
            ->where('tblproducts.servertype', 'moddhosting')
            ->where('tblhosting.server', $serverId)
            ->whereIn('tblhosting.domainstatus', ['Active', 'Suspended']);
        if ($tenant !== null) {
            $services->where('tblhosting.domain', $tenant);
        }

        $domains = [];
        foreach ($services->select('tblhosting.id', 'tblhosting.domain')->get() as $service) {
            $domain = (string) $service->domain;
            if (trim($domain) === '') {
                continue;
            }
            $key = strtolower($domain);
            $domains[$key] = array_key_exists($key, $domains) ? null : [$domain, (int) $service->id];
        }

        $tenants = [];
        $serviceId = (int) ($this->params['serviceid'] ?? 0);
        foreach ($domains as $match) {
            if ($match === null) {
                continue;
            }
            [$domain, $id] = $match;
            if ($tenant === null || $serviceId === 0 || $id === $serviceId) {
                $tenants[$tenant ?? $domain] = $id;
            }
        }
        return $tenants;
    }

    /** @return array<int, Usage> */
    private function storage(?int $serviceId): array
    {
        try {
            $client = \moddhosting_client($this->params);
            if ($serviceId === null) {
                $services = $client->request('GET', '/v1/services')['services'] ?? [];
            } else {
                $services = [$client->request('GET', '/v1/services/whmcs-' . $serviceId)];
            }
        } catch (\RuntimeException | \InvalidArgumentException $error) {
            \logModuleCall('moddhosting', 'Storage usage unavailable', [], [
                'http_status' => $error instanceof ApiException ? $error->status : 0,
            ]);
            return [];
        }

        $collectedAt = time();
        $storage = [];
        foreach (is_array($services) ? $services : [] as $service) {
            $id = $service['id'] ?? null;
            $bytes = $service['dataset_used_bytes'] ?? null;
            if (is_string($id) && preg_match('/^whmcs-([1-9][0-9]*)$/D', $id, $match) === 1
                && ($service['dataset_exists'] ?? null) === true && is_int($bytes) && $bytes >= 0) {
                $storage[(int) $match[1]] = $this->monthlyUsage($bytes / 1048576, $collectedAt);
            }
        }
        return $storage;
    }

    /** @return array{collected_at: int, month: string, downloads: array<int, int>}|null */
    private function bandwidth(): ?array
    {
        try {
            $snapshot = \moddhosting_client($this->params)->request('GET', '/v1/usage/bandwidth');
            return \moddhosting_parse_bandwidth_snapshot($snapshot, time());
        } catch (\RuntimeException | \InvalidArgumentException $error) {
            if (!$error instanceof ApiException || $error->status !== 404) {
                \logModuleCall('moddhosting', 'Bandwidth usage unavailable', [], [
                    'http_status' => $error instanceof ApiException ? $error->status : 0,
                    'reason' => $error->getMessage(),
                ]);
            }
            return null;
        }
    }

    private function emailRelay(): ?ApiClient
    {
        $settings = Capsule::table('tbladdonmodules')->where('module', 'moddhosting');
        $url = trim((string) (clone $settings)->where('setting', 'emailRelayUrl')->value('value'));
        $token = trim((string) (clone $settings)->where('setting', 'emailRelayToken')->value('value'));
        if ($url === '' && $token === '') {
            return null;
        }
        try {
            return ApiClient::forEmailRelay($url, $token, timeout: 10);
        } catch (\InvalidArgumentException $error) {
            \logModuleCall('moddhosting', 'Email usage configuration', [], $error->getMessage());
            return null;
        }
    }

    private function emailUsage(ApiClient $relay, int $id): ?Usage
    {
        $response = $relay->request('GET', '/~emailrelay/usage?whmcsId=' . $id);
        $collectedAt = time();
        $month = gmdate('Y-m', $collectedAt);
        $count = $response['emailsSent'] ?? null;
        if (($response['whmcsId'] ?? null) !== $id || ($response['month'] ?? null) !== $month || !is_int($count) || $count < 0) {
            \logModuleCall('moddhosting', 'Invalid email usage response', ['service_id' => $id], []);
            return null;
        }

        // Keep the addon's existing current-month displays in sync with native collection.
        try {
            Capsule::table('mod_moddhosting_services')->updateOrInsert(
                ['service_id' => $id],
                ['email_usage_month' => $month, 'emails_sent' => $count],
            );
        } catch (\RuntimeException $error) {
            \logModuleCall('moddhosting', 'Email usage display cache unavailable', ['service_id' => $id], get_debug_type($error));
        }

        return $this->monthlyUsage($count, $collectedAt);
    }

    private function monthlyUsage(int|float $value, int $collectedAt, ?string $month = null): Usage
    {
        // Use the same month key as the history view, even if the controller's local month has just changed.
        $start = new DateTimeImmutable(($month ?? gmdate('Y-m', $collectedAt)) . '-01T00:00:00Z');
        return new Usage($value, $collectedAt, $start->getTimestamp(), $start->modify('+1 month')->getTimestamp() - 1);
    }
}
