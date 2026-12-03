<?php

declare(strict_types=1);

use ModdHosting\ApiClient;
use ModdHosting\ApiException;
use ModdHosting\UsageMetricsProvider;
use WHMCS\Database\Capsule;
use WHMCS\UsageBilling\Contracts\Metrics\ProviderInterface;

if (!defined('WHMCS')) {
    exit('This file cannot be accessed directly');
}

require_once __DIR__ . '/lib/ApiException.php';
require_once __DIR__ . '/lib/ApiClient.php';
require_once __DIR__ . '/lib/MatomoClient.php';
require_once __DIR__ . '/lib/matomo.php';
require_once __DIR__ . '/lib/email.php';
require_once __DIR__ . '/lib/bandwidth.php';
require_once __DIR__ . '/lib/email-usage.php';

/** @return array<string, mixed> */
function moddhosting_MetaData(): array
{
    return [
        'DisplayName' => 'Modd Container Hosting',
        'APIVersion' => '1.1',
        'RequiresServer' => true,
        'DefaultSSLPort' => 443,
        'ListAccountsUniqueIdentifierField' => 'domain',
    ];
}

/** @param array<string, mixed> $params */
function moddhosting_MetricProvider(array $params): ProviderInterface
{
    require_once __DIR__ . '/lib/UsageMetricsProvider.php';
    return new UsageMetricsProvider($params);
}

/** @return array<string, mixed> */
function moddhosting_ConfigOptions(): array
{
    return [];
}

/** @param array<string, mixed> $params */
function moddhosting_CreateAccount(array $params): string
{
    $result = moddhosting_provision($params);
    if ($result === 'success') {
        moddhosting_email_setup($params, automatic: true);
    }
    return $result;
}

/** @param array<string, mixed> $params */
function moddhosting_provision(array $params): string
{
    try {
        $stagingDomain = moddhosting_selected_staging($params);
        $body = [
            'main_domain' => (string) $params['domain'],
            'staging_domain' => $stagingDomain,
            'public_ipv4' => trim((string) $params['serverip']),
            'version' => moddhosting_selected_version($params),
            'display_name' => 'WHMCS service ' . (int) $params['serviceid'],
            'package' => moddhosting_package($params),
            'force_redeploy' => (bool) ($params['force_redeploy'] ?? false),
        ];
        if (!$body['force_redeploy']) {
            moddhosting_enable_dns((int) $params['serviceid'], $body['main_domain']);
        }
        $body['matomo_id'] = moddhosting_matomo_id($params, true, $stagingDomain);
        return moddhosting_call($params, 'PUT', '/v1/services/' . moddhosting_service_id($params), $body);
    } catch (\Throwable $error) {
        return $error->getMessage();
    }
}

function moddhosting_enable_dns(int $serviceId, string $hostname): void
{
    $hostname = strtolower(rtrim(trim($hostname), '.'));
    if (filter_var($hostname, FILTER_VALIDATE_DOMAIN, FILTER_FLAG_HOSTNAME) === false) {
        throw new \InvalidArgumentException('WHMCS DNS requires a valid hosting hostname.');
    }

    $addon = dirname(__DIR__, 2) . '/addons/whmcs_dns/whmcs_dns.php';
    if (!function_exists('whmcs_dns_enable_domain') && is_file($addon)) {
        require_once $addon;
    }
    if (!function_exists('whmcs_dns_enable_domain')
        || !function_exists('whmcs_dns_cpanel_record_context')
        || !function_exists('whmcs_dns_provider_record_config')) {
        throw new \RuntimeException('Install and activate a compatible WHMCS DNS addon to create Modd Hosting services.');
    }

    // The addon's hostname-only lookup includes pending services and rejects conflicting claims.
    $context = whmcs_dns_cpanel_record_context(0, '', $hostname);
    $clientId = (int) Capsule::table('tblhosting')->where('id', $serviceId)->value('userid');
    if ($clientId <= 0 || $context['client_id'] !== $clientId) {
        throw new \RuntimeException('The WHMCS DNS zone does not match the hosting service owner.');
    }

    $config = whmcs_dns_provider_record_config($context['zone']);
    try {
        whmcs_dns_enable_domain($clientId, $config);
    } catch (\Throwable $error) {
        throw new \RuntimeException('WHMCS DNS could not enable hosting for ' . $context['zone'] . '. Check the DNS addon and provider zone.', 0, $error);
    }
}

/** @return array<string, string> */
function moddhosting_AdminCustomButtonArray(): array
{
    return ['Deploy' => 'deploy', 'Reconnect DNS' => 'reconnectDns', 'Setup Email' => 'setupEmail'];
}

/** @param array<string, mixed> $params */
function moddhosting_deploy(array $params): string
{
    $params['force_redeploy'] = true;
    return moddhosting_provision($params);
}

/** @param array<string, mixed> $params */
function moddhosting_ChangePackage(array $params): string
{
    return moddhosting_deploy($params);
}

/** @param array<string, mixed> $params */
function moddhosting_reconnectDns(array $params): string
{
    return moddhosting_call($params, 'POST', '/v1/services/' . moddhosting_service_id($params) . '/dns/reconnect');
}

/** @param array<string, mixed> $params */
function moddhosting_setupEmail(array $params): string
{
    return moddhosting_email_setup($params);
}

/** @param array<string, mixed> $params */
function moddhosting_SuspendAccount(array $params): string
{
    return moddhosting_call($params, 'POST', '/v1/services/' . moddhosting_service_id($params) . '/suspend');
}

/** @param array<string, mixed> $params */
function moddhosting_UnsuspendAccount(array $params): string
{
    try {
        return moddhosting_call($params, 'POST', '/v1/services/' . moddhosting_service_id($params) . '/resume', [
            'package' => moddhosting_package($params),
            'matomo_id' => moddhosting_matomo_id($params, false),
        ]);
    } catch (\Throwable $error) {
        return $error->getMessage();
    }
}

/** @param array<string, mixed> $params */
function moddhosting_TerminateAccount(array $params): string
{
    return moddhosting_call($params, 'POST', '/v1/services/' . moddhosting_service_id($params) . '/terminate');
}

/**
 * @param array<string, mixed> $params
 * @return array<string, mixed>
 */
function moddhosting_TestConnection(array $params): array
{
    try {
        moddhosting_client($params)->request('GET', '/v1/info');
        return ['success' => true, 'error' => ''];
    } catch (\Throwable $error) {
        return ['success' => false, 'error' => $error->getMessage()];
    }
}

/** @param array<string, mixed> $params */
function moddhosting_UsageUpdate(array $params): void
{
    $serverId = (int) ($params['serverid'] ?? 0);
    if ($serverId <= 0) {
        return;
    }
    try {
        moddhosting_service_lock('bandwidth-server', $serverId, static function () use ($params, $serverId): void {
            if (!isset($params['serverport'])) {
                $params['serverport'] = Capsule::table('tblservers')->where('id', $serverId)->value('port');
            }
            $snapshot = moddhosting_client($params)->request('GET', '/v1/usage/bandwidth');
            moddhosting_import_bandwidth($serverId, $snapshot, time());
        });
    } catch (\Throwable $error) {
        if ($error instanceof ApiException && $error->status === 404) {
            return;
        }
        logModuleCall('moddhosting', __FUNCTION__, ['server_id' => $serverId], $error->getMessage(), [], [(string) ($params['serverpassword'] ?? '')]);
    }
}

/**
 * @param array<string, mixed> $params
 * @return array<string, mixed>
 */
function moddhosting_AdminServicesTabFields(array $params): array
{
    $localFields = [
        'Matomo Site ID' => moddhosting_matomo_field($params),
        'Email Domain' => moddhosting_email_field($params),
    ];
    $field = static fn(string $name, string $value): string => '<span data-moddhosting-status="' . $name . '">' . $value . '</span>';
    try {
        $id = (int) ($params['serviceid'] ?? 0);
        $emailsSent = moddhosting_email_usage([$id])[$id] ?? null;
        $localFields['Emails Sent This Month'] = $field('email', $emailsSent === null ? '—' : number_format($emailsSent));
        $client = moddhosting_client($params);
        $versions = moddhosting_versions($params);
        $selectedVersion = moddhosting_selected_version($params, $versions);
        $versionOptions = '';
        foreach ($versions as $version) {
            $tag = (string) $version['version'];
            $versionOptions .= '<option value="' . moddhosting_escape($tag) . '"' . ($tag === $selectedVersion ? ' selected' : '') . '>'
                . moddhosting_escape($tag) . '</option>';
        }
        $info = $client->request('GET', '/v1/info');
        $stagingSuffix = moddhosting_staging_suffix($params, $info);
        $requestedStaging = moddhosting_selected_staging($params, $stagingSuffix);
        $stagingLabel = $requestedStaging === '' ? '' : substr($requestedStaging, 0, -strlen('.' . $stagingSuffix));
        try {
            $status = $client->request('GET', '/v1/services/' . moddhosting_service_id($params));
        } catch (ApiException $error) {
            if ($error->status !== 404) {
                throw $error;
            }
            $status = [];
        }
        $requestedHost = strtolower(rtrim(trim((string) ($params['domain'] ?? '')), '.'));
        $deployedHost = (string) ($status['main_domain'] ?? '');
        $deployedStaging = (string) ($status['staging_domain'] ?? '');
        $hostnameStatus = moddhosting_hostname_status($requestedHost, $requestedStaging, $status);
        $defaultStaging = moddhosting_default_staging_label((string) ($params['domain'] ?? ''));
        $autoRefresh = moddhosting_action_running($status) ? moddhosting_status_refresh_script() : '';
        return $localFields + [
            'Image Version' => '<input type="hidden" name="moddhosting_fields" value="1"><select name="modulefields[0]" class="form-control">' . $versionOptions . '</select>',
            'Staging Hostname' => '<div class="input-group" style="max-width:500px"><input type="text" name="modulefields[1]" class="form-control" maxlength="32" value="'
                . moddhosting_escape($stagingLabel) . '" placeholder="Blank to disable staging"><span class="input-group-addon">.'
                . moddhosting_escape($stagingSuffix) . '</span><span class="input-group-btn"><button type="button" class="btn btn-default" data-staging-label="'
                . moddhosting_escape($defaultStaging) . '" onclick="this.closest(\'.input-group\').querySelector(\'input\').value=this.dataset.stagingLabel">Default</button></span></div>',
            'Hostname' => $field('hostname', moddhosting_hostname_summary($deployedHost, $deployedStaging, $hostnameStatus)),
            'DNS Status' => $field('dns', moddhosting_dns_summary($status)),
            'Controller State' => $field('state', moddhosting_escape((string) ($status['state'] ?? 'unknown'))),
            'Deployed Version' => $field('version', moddhosting_deployed_version($params, $status)),
            'Disk Used' => $field('disk', number_format((int) ($status['dataset_used_bytes'] ?? 0)) . ' bytes'),
            'Monthly Traffic' => $field('traffic', number_format((int) ($status['metrics']['monthly_traffic_bytes'] ?? 0)) . ' bytes'),
            'Last Controller Check' => $field('checked', gmdate('c') . $autoRefresh),
            'Controller Error' => $field('error', moddhosting_escape((string) ($status['last_error'] ?? ''))),
        ];
    } catch (\Throwable $error) {
        return $localFields + ['Controller Error' => moddhosting_escape($error->getMessage())];
    }
}

/**
 * @param array<string, mixed> $params
 * @param list<array<string, mixed>>|null $versions
 */
function moddhosting_AdminServicesTabFieldsSave(array $params, ?array $versions = null): void
{
    $config = [];
    if (array_key_exists('moddhosting_matomo_id', $_POST)) {
        $config['matomo_id'] = $_POST['moddhosting_matomo_id'];
    }
    if (array_key_exists('moddhosting_email_domain', $_POST)) {
        $config['email_domain'] = $_POST['moddhosting_email_domain'];
    }
    if (($_POST['moddhosting_fields'] ?? '') === '1') {
        $fields = $_POST['modulefields'] ?? [];
        $config += [
            'image_version' => is_array($fields) ? ($fields[0] ?? '') : '',
            'staging_hostname' => is_array($fields) ? ($fields[1] ?? '') : '',
        ];
    }
    if ($config !== []) {
        moddhosting_save_service_config($params, $config, $versions, empty($_POST['moddhosting_matomo_reset']));
    }
}

/**
 * @param array<string, mixed> $params
 * @param list<array<string, mixed>>|null $versions
 */
function moddhosting_updateConfig(array $params, ?array $versions = null): string
{
    try {
        $config = array_intersect_key(array_merge($params, $_POST), array_flip(['image_version', 'staging_hostname', 'matomo_id', 'email_domain']));
        moddhosting_save_service_config($params, $config, $versions);
        return 'success';
    } catch (\Throwable $error) {
        return $error->getMessage();
    }
}

/**
 * @param array<string, mixed> $params
 * @param array<string, mixed> $config
 * @param list<array<string, mixed>>|null $versions
 */
function moddhosting_save_service_config(array $params, array $config, ?array $versions = null, bool $preservePending = false): void
{
    $values = [];
    if (array_key_exists('image_version', $config)) {
        if (!is_string($config['image_version'])) {
            throw new \InvalidArgumentException('Image version must be a string.');
        }
        $version = trim($config['image_version']);
        if (($versions !== null || $version === '' || $version !== Capsule::table('mod_moddhosting_services')
                ->where('service_id', (int) $params['serviceid'])->value('image_version'))
            && !in_array($version, array_column($versions ?? moddhosting_versions($params), 'version'), true)) {
            throw new \InvalidArgumentException('Select an image version available from the controller.');
        }
        $values['image_version'] = $version;
    }
    if (array_key_exists('staging_hostname', $config)) {
        if (!is_string($config['staging_hostname'])) {
            throw new \InvalidArgumentException('Staging hostname must be a string.');
        }
        $staging = strtolower(trim($config['staging_hostname']));
        if ($staging !== '' && !moddhosting_valid_staging_label($staging)) {
            throw new \InvalidArgumentException('Staging hostname must be a valid DNS label of at most 32 characters.');
        }
        $values['staging_label'] = $staging;
    }
    if (array_key_exists('matomo_id', $config)) {
        $values['matomo_id'] = moddhosting_parse_matomo_id($config['matomo_id']);
        $values['matomo_attempt'] = null;
        $values['matomo_last_error'] = null;
    }
    if (array_key_exists('email_domain', $config)) {
        $domain = moddhosting_parse_email_domain($config['email_domain']);
        $values['email_domain'] = $domain === '' ? null : $domain;
    }
    if ($values === []) {
        throw new \InvalidArgumentException('Provide image_version, staging_hostname, matomo_id or email_domain.');
    }
    $save = static function () use ($params, $values, $preservePending): void {
        if (array_key_exists('matomo_id', $values)) {
            $savedId = moddhosting_parse_matomo_id(Capsule::table('mod_moddhosting_services')
                ->where('service_id', (int) $params['serviceid'])->value('matomo_id'));
            if ($savedId === $values['matomo_id'] && ($preservePending || $savedId !== null)) {
                unset($values['matomo_last_error']);
                if ($preservePending) {
                    unset($values['matomo_attempt']);
                }
            }
        }
        Capsule::table('mod_moddhosting_services')->updateOrInsert(
            ['service_id' => (int) $params['serviceid']],
            $values,
        );
    };
    if (array_key_exists('matomo_id', $values)) {
        moddhosting_service_lock('matomo', (int) $params['serviceid'], $save);
    } else {
        $save();
    }
}

/**
 * @param array<string, mixed> $params
 * @return array<string, mixed>
 */
function moddhosting_ClientArea(array $params): array
{
	$id = moddhosting_service_id($params);
	$token = '';
	$expires = '';
	try {
		$client = moddhosting_client($params);
		$status = moddhosting_public_status($client->request('GET', '/v1/services/' . $id));
		$monitor = $client->request('POST', '/v1/services/' . $id . '/monitor-token', ['origin' => moddhosting_origin($params)]);
		$token = is_string($monitor['token'] ?? null) ? $monitor['token'] : '';
		$expires = is_string($monitor['expires_at'] ?? null) ? $monitor['expires_at'] : '';
	} catch (\Throwable $error) {
		$status = ['id' => moddhosting_service_id($params), 'state' => 'unavailable', 'phase' => 'failed', 'message' => 'Live status is temporarily unavailable.', 'deployments' => []];
	}
	return ['templatefile' => 'clientarea', 'vars' => [
		'controllerStatusJSON' => json_encode($status, JSON_HEX_TAG | JSON_HEX_AMP | JSON_HEX_APOS | JSON_HEX_QUOT | JSON_THROW_ON_ERROR),
		'monitorTokenJSON' => json_encode($token, JSON_HEX_TAG | JSON_HEX_AMP | JSON_HEX_APOS | JSON_HEX_QUOT | JSON_THROW_ON_ERROR),
		'monitorExpiryJSON' => json_encode($expires, JSON_HEX_TAG | JSON_HEX_AMP | JSON_HEX_APOS | JSON_HEX_QUOT | JSON_THROW_ON_ERROR),
		'monitorUrlJSON' => json_encode(moddhosting_websocket_url($params, $id), JSON_HEX_TAG | JSON_HEX_AMP | JSON_HEX_APOS | JSON_HEX_QUOT | JSON_THROW_ON_ERROR),
	]];
}

/**
 * @param array<string, mixed> $status
 * @return array<string, mixed>
 */
function moddhosting_public_status(array $status): array
{
	return array_intersect_key($status, array_flip(['id', 'state', 'phase', 'operation', 'live_deploy', 'target_deploy', 'target_version', 'updated_at', 'message', 'deployments']));
}

/** @param array<string, mixed> $params */
function moddhosting_origin(array $params): string
{
	$url = (string) ($params['systemurl'] ?? \WHMCS\Config\Setting::getValue('SystemURL'));
	$parts = parse_url($url);
	if (($parts['scheme'] ?? '') !== 'https' || empty($parts['host'])) {
		throw new \RuntimeException('WHMCS System URL must use HTTPS for live status.');
	}
	return 'https://' . $parts['host'] . (isset($parts['port']) ? ':' . $parts['port'] : '');
}

/** @param array<string, mixed> $params */
function moddhosting_websocket_url(array $params, string $id): string
{
	$host = trim((string) ($params['serverhostname'] ?: $params['serverip']));
	$port = (int) ($params['serverport'] ?? 443) ?: 443;
	return 'wss://' . $host . ':' . $port . '/v1/services/' . rawurlencode($id) . '/status/ws';
}

/**
 * @param array<string, mixed> $params
 * @param array<string, mixed>|null $body
 */
function moddhosting_call(array $params, string $method, string $path, ?array $body = null): string
{
    try {
        $response = moddhosting_client($params)->request($method, $path, $body);
        logModuleCall('moddhosting', $method . ' ' . $path, $body, $response, [], [(string) $params['serverpassword']]);
        return 'success';
    } catch (\Throwable $error) {
        logModuleCall('moddhosting', $method . ' ' . $path, $body, $error->getMessage(), [], [(string) $params['serverpassword']]);
        return $error->getMessage();
    }
}

/** @param array<string, mixed> $params */
function moddhosting_client(array $params): ApiClient
{
    $host = trim((string) (($params['serverhostname'] ?? '') ?: ($params['serverip'] ?? '')));
    if ($host === '') {
        throw new \InvalidArgumentException('Controller hostname is required');
    }
    $port = (int) ($params['serverport'] ?? 443);
    return ApiClient::forController('https://' . $host . ':' . ($port ?: 443), (string) ($params['serverpassword'] ?? ''));
}

/**
 * @param array<string, mixed> $params
 * @return list<array<string, mixed>>
 */
function moddhosting_versions(array $params): array
{
    $versions = moddhosting_client($params)->request('GET', '/v1/image/versions')['versions'] ?? [];
    if (is_array($versions)) {
        $versions = array_filter($versions, static fn(mixed $version): bool =>
            is_array($version) && is_string($version['version'] ?? null) && $version['version'] !== '');
    }
    if (!is_array($versions) || $versions === []) {
        throw new \RuntimeException('No image versions are available from the controller.');
    }
    return array_values($versions);
}

/**
 * @param array<string, mixed> $params
 * @param list<array<string, mixed>>|null $versions
 */
function moddhosting_selected_version(array $params, ?array $versions = null): string
{
    $versions ??= moddhosting_versions($params);
    $version = trim((string) (Capsule::table('mod_moddhosting_services')
        ->where('service_id', (int) $params['serviceid'])->value('image_version') ?? ''));
    if ($version === '') {
        $version = (string) $versions[0]['version'];
        Capsule::table('mod_moddhosting_services')->updateOrInsert(
            ['service_id' => (int) $params['serviceid']],
            ['image_version' => $version],
        );
    }
    if (!in_array($version, array_column($versions, 'version'), true)) {
        throw new \InvalidArgumentException('The service image version is not available from the controller.');
    }
    return $version;
}

/**
 * @param array<string, mixed> $params
 * @param array<string, mixed>|null $info
 */
function moddhosting_staging_suffix(array $params, ?array $info = null): string
{
    $info ??= moddhosting_client($params)->request('GET', '/v1/info');
    $suffix = strtolower(trim((string) ($info['staging_suffix'] ?? ''), '.'));
    if ($suffix === '') {
        throw new \RuntimeException('The controller did not provide its staging hostname suffix.');
    }
    return $suffix;
}

/** @param array<string, mixed> $params */
function moddhosting_selected_staging(array $params, ?string $suffix = null): string
{
    $staging = strtolower(trim((string) (Capsule::table('mod_moddhosting_services')
        ->where('service_id', (int) $params['serviceid'])->value('staging_label') ?? ''), '.'));
    if ($staging === '') {
        return '';
    }
    $suffix ??= moddhosting_staging_suffix($params);
    if (str_ends_with($staging, '.' . $suffix)) {
        return $staging;
    }
    if (!moddhosting_valid_staging_label($staging)) {
        throw new \InvalidArgumentException('Staging hostname must be a valid DNS label of at most 32 characters.');
    }
    return $staging . '.' . $suffix;
}

/**
 * @param array<string, mixed> $params
 * @return array<string, string>
 */
function moddhosting_package(array $params): array
{
    $model = $params['model'] ?? null;
    $product = is_object($model) ? ($model->product ?? null) : null;
    $group = is_object($product) ? ($product->productGroup ?? null) : null;
    $activeSlug = is_object($product) ? ($product->activeSlug ?? null) : null;
    $planSlug = is_object($activeSlug) ? trim((string) ($activeSlug->slug ?? '')) : '';
    $planName = is_object($product) ? trim((string) ($product->name ?? '')) : '';
    $groupSlug = is_object($group) ? trim((string) ($group->slug ?? '')) : '';
    $groupName = is_object($group) ? trim((string) ($group->name ?? '')) : '';

    $planSlug = $planSlug === '' ? 'Unknown' : $planSlug;
    $planName = $planName === '' ? 'Unknown' : $planName;
    $groupSlug = $groupSlug === '' ? 'Unknown' : $groupSlug;
    $groupName = $groupName === '' ? 'Unknown' : $groupName;

    $package = ['plan' => $planSlug . '|' . $planName, 'group' => $groupSlug . '|' . $groupName];
    $optionValues = [];
    $options = $params['configoptions'] ?? [];
    if (!is_array($options)) {
        throw new \InvalidArgumentException('WHMCS configurable options must be an array.');
    }
    foreach ($options as $code => $value) {
        if (!is_string($code) || preg_match('/^[a-z][a-z0-9_]{0,62}$/D', $code) !== 1 || isset($package[$code])) {
            throw new \InvalidArgumentException('Invalid or reserved configurable option code: ' . (string) $code);
        }
        if (!is_scalar($value) && $value !== null) {
            throw new \InvalidArgumentException('Configurable option values must be scalar.');
        }
        $optionValues[$code] = (string) $value;
    }
    ksort($optionValues);
    $optionLimit = 20 - count($package);
    if (count($optionValues) > $optionLimit) {
        $discardedCodes = array_keys(array_slice($optionValues, $optionLimit, null, true));
        logModuleCall('moddhosting', 'package variables truncated', [
            'service_id' => (int) ($params['serviceid'] ?? 0),
            'attempted_count' => count($package) + count($optionValues),
        ], ['discarded_codes' => $discardedCodes]);
        $optionValues = array_slice($optionValues, 0, $optionLimit, true);
    }
    $package += $optionValues;
    ksort($package);
    return $package;
}

function moddhosting_valid_staging_label(string $label): bool
{
    return strlen($label) <= 32 && preg_match('/^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$/D', $label) === 1;
}

function moddhosting_default_staging_label(string $domain): string
{
    return rtrim(substr(str_replace('.', '-', strtolower(rtrim(trim($domain), '.'))), 0, 32), '-');
}

function moddhosting_hostname_summary(string $live, string $staging, string $status): string
{
    $live = $live === '' ? 'not provisioned' : '<a href="https://' . moddhosting_escape($live) . '" target="_blank" rel="noopener noreferrer">' . moddhosting_escape($live) . '</a>';
    $staging = $staging === '' ? 'disabled' : '<a href="https://' . moddhosting_escape($staging) . '" target="_blank" rel="noopener noreferrer">' . moddhosting_escape($staging) . '</a>';
    return $live . ' (Staging: ' . $staging . ') ' . $status;
}

/**
 * @param array<string, mixed> $params
 * @param array<string, mixed> $status
 */
function moddhosting_deployed_version(array $params, array $status): string
{
    $slot = $status['live_deploy'] ?? '';
    $version = moddhosting_escape((string) ($status['version'] ?? 'not provisioned'));
    if (!in_array($slot, ['blue', 'green'], true)) {
        return $version . ' (' . moddhosting_service_id($params) . '-unknown)';
    }

    $container = strtoupper(moddhosting_service_id($params)) . '-' . $slot;
    $summary = $version . ' (' . $container . ')';
    if (($status['deployments'][$slot]['runtime'] ?? '') !== 'running') {
        return $summary;
    }

    $serverHost = strtolower(rtrim(trim((string) ($params['serverhostname'] ?? '')), '.'));
    if (!preg_match('/\Acontrol(\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.modd\.net\.au)\z/', $serverHost, $matches)) {
        return $summary;
    }

    $query = http_build_query([
        'g0.range_input' => '24h',
        'g0.relative_time' => 'last_24_hours',
        'step' => '15m',
        'extra_stream_filters' => json_encode(['f' => 'CONTAINER_NAME', 'o' => 'eq', 'v' => $container], JSON_THROW_ON_ERROR),
        'query' => '*',
    ], '', '&', PHP_QUERY_RFC3986);
    $url = 'https://logs' . $matches[1] . '/select/vmui/?#/?' . $query;
    return $summary . ' <a href="' . moddhosting_escape($url) . '" target="_blank" rel="noopener noreferrer">View logs</a>';
}

/** @param array<string, mixed> $status */
function moddhosting_hostname_status(string $requestedHost, string $requestedStaging, array $status): string
{
    $deployedHost = (string) ($status['main_domain'] ?? '');
    $inSync = $deployedHost !== '' && $requestedHost === $deployedHost
        && $requestedStaging === (string) ($status['staging_domain'] ?? '');
    if ($inSync) {
        return '<span class="text-success">&#10003; In sync</span>';
    }
    if (moddhosting_action_running($status)) {
        return '<span class="text-warning">&#10007; Update in progress</span>';
    }
    if ($deployedHost === '') {
        return '<span class="text-warning">&#10007; Not deployed &mdash; run Create or Deploy</span>';
    }
    return '<span class="text-warning">&#10007; Out of sync &mdash; click Deploy to update the live hostname</span>';
}

/** @param array<string, mixed> $status */
function moddhosting_action_running(array $status): bool
{
    return ($status['dns_status'] ?? '') === 'pending'
        || in_array((string) ($status['phase'] ?? ''), ['provisioning', 'starting', 'waiting_for_health', 'routing', 'draining', 'stopping', 'deleting'], true);
}

function moddhosting_status_refresh_script(): string
{
    return ' <span class="text-muted" data-moddhosting-refresh>Refreshing every 3 seconds while the action runs.</span><script>(function(){function schedule(){setTimeout(refresh,3000);}function refresh(){var request=new XMLHttpRequest();var url=new URL(location.href);url.searchParams.set("_moddhosting_status",Date.now());request.open("GET",url);request.timeout=10000;request.onload=function(){if(request.status<200||request.status>=300){schedule();return;}var page=new DOMParser().parseFromString(request.responseText,"text/html");var values={};[].forEach.call(page.querySelectorAll("[data-moddhosting-status]"),function(node){values[node.dataset.moddhostingStatus]=node.innerHTML;});[].forEach.call(document.querySelectorAll("[data-moddhosting-status]"),function(node){var value=values[node.dataset.moddhostingStatus];if(value!==undefined){node.innerHTML=value;}});if(page.querySelector("[data-moddhosting-refresh]")){schedule();}};request.onerror=request.ontimeout=schedule;request.send();}schedule();}());</script>';
}

/** @param array<string, mixed> $status */
function moddhosting_dns_summary(array $status): string
{
    $state = match ((string) ($status['dns_status'] ?? '')) {
        'in_sync' => '<span class="text-success">&#10003; In sync</span>',
        'pending' => '<span class="text-warning">Pending</span>',
        'error' => '<span class="text-danger">&#10007; Error</span>',
        default => $status === [] ? 'not provisioned' : 'disabled',
    };
    $error = trim((string) ($status['dns_last_error'] ?? ''));
    $syncedAt = trim((string) ($status['dns_synced_at'] ?? ''));
    return $state . ($error === '' ? ' (No Errors)' : ' (Error: ' . moddhosting_escape($error) . ')')
        . ' Last Synced: ' . moddhosting_escape($syncedAt === '' ? 'never' : $syncedAt);
}

/** @param array<string, mixed> $params */
function moddhosting_service_id(array $params): string
{
    return 'whmcs-' . (int) $params['serviceid'];
}

/**
 * @template T
 * @param callable(): T $callback
 * @return T
 */
function moddhosting_service_lock(string $operation, int $serviceId, callable $callback): mixed
{
    $connection = Capsule::connection();
    $name = 'moddhosting:' . $operation . ':' . $serviceId;
    $lock = $connection->selectOne('SELECT GET_LOCK(?, 30) AS acquired', [$name]);
    if ((int) ($lock->acquired ?? 0) !== 1) {
        throw new \RuntimeException(ucfirst($operation) . ' service configuration is busy; retry later.');
    }
    try {
        return $callback();
    } finally {
        $connection->selectOne('SELECT RELEASE_LOCK(?) AS released', [$name]);
    }
}

function moddhosting_escape(string $value): string
{
    return htmlspecialchars($value, ENT_QUOTES | ENT_SUBSTITUTE, 'UTF-8');
}
