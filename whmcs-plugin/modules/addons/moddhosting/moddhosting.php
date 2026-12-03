<?php

declare(strict_types=1);

use ModdHosting\ApiClient;
use Illuminate\Database\Schema\Blueprint;
use WHMCS\Database\Capsule;

if (!defined('WHMCS')) {
    exit('This file cannot be accessed directly');
}

require_once dirname(__DIR__, 2) . '/servers/moddhosting/lib/ApiException.php';
require_once dirname(__DIR__, 2) . '/servers/moddhosting/lib/ApiClient.php';
require_once dirname(__DIR__, 2) . '/servers/moddhosting/lib/email-usage.php';
require_once __DIR__ . '/lib/usage-history.php';

/** @return array<string, mixed> */
function moddhosting_config(): array
{
    return [
        'name' => 'Modd Hosting',
        'description' => 'Administrative controller visibility and manual lifecycle actions.',
        'version' => 'DEV',
        'author' => 'MODD Pty Ltd',
        'language' => 'english',
        'fields' => [
            'matomoUrl' => [
                'FriendlyName' => 'Matomo URL',
                'Type' => 'text',
                'Size' => '64',
                'Description' => 'Shared HTTPS Matomo installation URL.',
            ],
            'matomoToken' => [
                'FriendlyName' => 'Matomo API Token',
                'Type' => 'password',
                'Size' => '64',
                'Description' => 'Shared superuser API token, required by Matomo to create sites.',
            ],
            'emailRelayUrl' => [
                'FriendlyName' => 'Email Relay URL',
                'Type' => 'text',
                'Size' => '64',
                'Description' => 'Shared HTTPS base URL of the ModdEngine email relay.',
            ],
            'emailRelayToken' => [
                'FriendlyName' => 'Email Relay Setup Token',
                'Type' => 'password',
                'Size' => '64',
                'Description' => 'UKU user access token with root site superuser permission.',
            ],
            'accountInfoSecret' => [
                'FriendlyName' => 'Account Info API Secret',
                'Type' => 'password',
                'Size' => '64',
                'Description' => 'Set the same secret in ModdEngine Central. Generate it with: openssl rand -hex 32',
            ],
            'webhookToken' => [
                'FriendlyName' => 'Docker Hub Webhook Token',
                'Type' => 'password',
                'Size' => '64',
                'Description' => 'Generate a unique token, for example with: openssl rand -hex 32',
            ],
        ],
    ];
}

/** @return array<string, mixed> */
function moddhosting_activate(): array
{
    try {
        moddhosting_install();
        return ['status' => 'success', 'description' => 'Modd Hosting addon activated'];
    } catch (\Throwable $error) {
        return ['status' => 'error', 'description' => $error->getMessage()];
    }
}

/** @return array<string, mixed> */
function moddhosting_deactivate(): array
{
    return ['status' => 'success', 'description' => 'Modd Hosting addon deactivated'];
}

/** @param array<string, mixed> $vars */
function moddhosting_upgrade(array $vars): void
{
    moddhosting_install();
}

function moddhosting_install(): void
{
    $schema = Capsule::schema();
    if (!$schema->hasTable('mod_moddhosting_services')) {
        $schema->create('mod_moddhosting_services', static function (Blueprint $table): void {
            $table->unsignedInteger('service_id')->primary();
            $table->string('image_version', 128)->default('');
            $table->string('staging_label', 32)->default('');
        });
    } elseif (!$schema->hasColumn('mod_moddhosting_services', 'image_version')) {
        $schema->table('mod_moddhosting_services', static function (Blueprint $table): void {
            $table->string('image_version', 128)->default('');
        });
    }

    if (!$schema->hasColumn('mod_moddhosting_services', 'matomo_id')) {
        $schema->table('mod_moddhosting_services', static function (Blueprint $table): void {
            $table->unsignedInteger('matomo_id')->nullable();
        });
    }
    if (!$schema->hasColumn('mod_moddhosting_services', 'matomo_attempt')) {
        $schema->table('mod_moddhosting_services', static function (Blueprint $table): void {
            $table->string('matomo_attempt', 64)->nullable();
        });
    }

    if (!$schema->hasColumn('mod_moddhosting_services', 'matomo_last_error')) {
        $schema->table('mod_moddhosting_services', static function (Blueprint $table): void {
            $table->string('matomo_last_error', 1024)->nullable();
        });
    }

    foreach (['email_domain' => 253, 'email_configured_domain' => 253, 'email_setup_error' => 255] as $column => $length) {
        if (!$schema->hasColumn('mod_moddhosting_services', $column)) {
            $schema->table('mod_moddhosting_services', static function (Blueprint $table) use ($column, $length): void {
                $table->string($column, $length)->nullable();
            });
        }
    }
    if (!$schema->hasColumn('mod_moddhosting_services', 'email_relay_id')) {
        $schema->table('mod_moddhosting_services', static function (Blueprint $table): void {
            $table->unsignedBigInteger('email_relay_id')->nullable();
        });
    }
    if (!$schema->hasColumn('mod_moddhosting_services', 'emails_sent')) {
        $schema->table('mod_moddhosting_services', static function (Blueprint $table): void {
            $table->unsignedBigInteger('emails_sent')->nullable();
        });
    }
    if (!$schema->hasColumn('mod_moddhosting_services', 'email_usage_month')) {
        $schema->table('mod_moddhosting_services', static function (Blueprint $table): void {
            $table->string('email_usage_month', 7)->nullable();
        });
    }

    $fields = Capsule::table('tblcustomfields')
        ->join('tblproducts', 'tblproducts.id', '=', 'tblcustomfields.relid')
        ->where('tblcustomfields.type', 'product')
        ->where('tblproducts.servertype', 'moddhosting')
        ->whereIn('tblcustomfields.fieldname', ['Image Version', 'Staging Hostname'])
        ->select('tblcustomfields.id', 'tblcustomfields.relid', 'tblcustomfields.fieldname')
        ->get();
    Capsule::connection()->transaction(static function () use ($fields): void {
        foreach ($fields as $field) {
            $values = Capsule::table('tblcustomfieldsvalues')->where('fieldid', (int) $field->id)->get();
            if ($field->fieldname === 'Staging Hostname') {
                foreach ($values as $value) {
                    Capsule::table('mod_moddhosting_services')->updateOrInsert(
                        ['service_id' => (int) $value->relid],
                        ['staging_label' => strtolower(trim((string) $value->value, '.'))],
                    );
                }
            } else {
                foreach ($values as $value) {
                    Capsule::table('mod_moddhosting_services')->updateOrInsert(
                        ['service_id' => (int) $value->relid],
                        ['image_version' => trim((string) $value->value)],
                    );
                }
            }
            Capsule::table('tblcustomfieldsvalues')->where('fieldid', (int) $field->id)->delete();
            Capsule::table('tblcustomfields')->where('id', (int) $field->id)->delete();
        }
    });
}

/** @param array<string, mixed> $vars */
function moddhosting_output(array $vars): void
{
    if (empty($_SESSION['adminid'])) {
        echo '<div class="alert alert-danger">Administrator access required.</div>';
        return;
    }
    $page = (string) ($_GET['page'] ?? 'overview');
    try {
        if ($_SERVER['REQUEST_METHOD'] === 'POST') {
            check_token('WHMCS.admin.default');
        }
        echo moddhosting_nav((string) $vars['modulelink']);
        match ($page) {
            'services' => moddhosting_services_page($vars),
            'service' => moddhosting_service_page($vars),
            'usage' => moddhosting_usage_page($vars),
            'bulk' => moddhosting_services_page($vars),
            'images' => moddhosting_images_page($vars),
            default => moddhosting_overview_page(),
        };
    } catch (\Throwable $error) {
        echo '<div class="alert alert-danger">' . moddhosting_h($error->getMessage()) . '</div>';
    }
}

/** @param array<string, mixed> $vars */
function moddhosting_images_page(array $vars): void
{
    if ($_SERVER['REQUEST_METHOD'] === 'POST') {
        $action = (string) ($_POST['action'] ?? '');
        $version = $action === 'pull-latest' ? '' : trim((string) ($_POST['version'] ?? ''));
        if ($action !== 'pull-latest' && ($action !== 'pull-version' || !moddhosting_valid_version($version))) {
            throw new \InvalidArgumentException('Enter a valid image version.');
        }
        moddhosting_render_pull_results(moddhosting_pull_all($version));
    }
	$statuses = moddhosting_pull_status_all();
    $token = trim((string) ($vars['webhookToken'] ?? ''));
    echo '<h2>Docker images</h2>';
    if ($token === '') {
        echo '<div class="alert alert-warning">Set a Docker Hub Webhook Token in the addon configuration to enable the webhook URL.</div>';
    } else {
        $webhook = rtrim(\WHMCS\Config\Setting::getValue('SystemURL'), '/') . '/index.php?m=moddhosting&token=' . rawurlencode($token);
        echo '<p>Docker Hub webhook URL:</p><pre>' . moddhosting_h($webhook) . '</pre>';
    }
    $formToken = moddhosting_h(generate_token('plain'));
    echo '<form method="post" class="form-inline"><input type="hidden" name="token" value="' . $formToken . '">'
        . '<input type="hidden" name="action" value="pull-latest"><button class="btn btn-primary">Pull latest v* on all controllers</button></form>'
        . '<h3>Pull a PR/dev version</h3><form method="post" class="form-inline"><input type="hidden" name="token" value="' . $formToken . '">'
        . '<input type="hidden" name="action" value="pull-version"><input class="form-control" name="version" maxlength="128" required placeholder="pr-123"> '
        . '<button class="btn btn-default">Pull specific version on all controllers</button></form>';
	moddhosting_render_pull_statuses($statuses);
	if (array_filter($statuses, static fn(array $status): bool => $status['status'] === 'pending') !== []) {
		$url = $vars['modulelink'] . '&page=images';
		echo '<script>setTimeout(function(){location.href=' . json_encode($url, JSON_HEX_TAG | JSON_HEX_AMP | JSON_HEX_APOS | JSON_HEX_QUOT) . ';},2000);</script>';
	}
}

/** @return list<array{server: string, version?: string, error?: string}> */
function moddhosting_pull_all(string $version): array
{
    $results = [];
    foreach (moddhosting_servers() as $server) {
        $name = moddhosting_server_name($server);
        try {
            $pulled = moddhosting_client_from_server($server)->request('POST', '/v1/image/pull', ['version' => $version]);
            $results[] = ['server' => $name, 'version' => (string) ($pulled['version'] ?? $version)];
        } catch (\Throwable $error) {
            $results[] = ['server' => $name, 'error' => $error->getMessage()];
        }
    }
    if ($results === []) {
        throw new \RuntimeException('No Modd Hosting servers are configured.');
    }
    return $results;
}

/** @return list<array{server: string, status: string, version?: string, error?: string}> */
function moddhosting_pull_status_all(): array
{
	$results = [];
	foreach (moddhosting_servers() as $server) {
		$name = moddhosting_server_name($server);
		try {
			$status = moddhosting_client_from_server($server)->request('GET', '/v1/image/pull');
			$results[] = [
				'server' => $name,
				'status' => (string) ($status['status'] ?? 'unknown'),
				'version' => (string) ($status['version'] ?? ''),
				'error' => (string) ($status['error'] ?? ''),
			];
		} catch (\Throwable $error) {
			$results[] = ['server' => $name, 'status' => 'failed', 'error' => $error->getMessage()];
		}
	}
	return $results;
}

/** @param list<array{server: string, version?: string, error?: string}> $results */
function moddhosting_render_pull_results(array $results): void
{
    echo '<h3>Pull results</h3><table class="table"><tbody>';
    foreach ($results as $result) {
        $error = $result['error'] ?? '';
        echo '<tr><td>' . moddhosting_h($result['server']) . '</td><td class="' . ($error === '' ? 'text-success' : 'text-danger') . '">'
            . moddhosting_h($error === '' ? 'Queued ' . ($result['version'] ?? '') : $error) . '</td></tr>';
    }
    echo '</tbody></table>';
}

/** @param list<array{server: string, status: string, version?: string, error?: string}> $statuses */
function moddhosting_render_pull_statuses(array $statuses): void
{
	if ($statuses === []) {
		return;
	}
	echo '<h3>Current pull status</h3><table class="table"><thead><tr><th>Controller</th><th>Status</th><th>Version</th></tr></thead><tbody>';
	foreach ($statuses as $status) {
		$error = (string) ($status['error'] ?? '');
		$state = (string) $status['status'];
		echo '<tr><td>' . moddhosting_h($status['server']) . '</td><td class="' . ($state === 'failed' ? 'text-danger' : ($state === 'completed' ? 'text-success' : '')) . '">'
			. moddhosting_h($error !== '' ? $state . ': ' . $error : $state) . '</td><td>' . moddhosting_h((string) ($status['version'] ?? '')) . '</td></tr>';
	}
	echo '</tbody></table>';
}

function moddhosting_valid_version(string $version): bool
{
    return preg_match('/^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$/D', $version) === 1;
}

/** @param array<string, mixed> $vars
 * @return array<string, mixed>
 */
function moddhosting_clientarea(array $vars): array
{
    if (($_GET['action'] ?? null) === 'account-info') {
        require_once __DIR__ . '/lib/account-info.php';
        moddhosting_account_info_endpoint($vars);
    }
    $status = 200;
    $message = 'Image pull queued.';
    $configured = trim((string) ($vars['webhookToken'] ?? ''));
    $provided = (string) ($_GET['token'] ?? '');
    if ($_SERVER['REQUEST_METHOD'] !== 'POST') {
        $status = 405;
        $message = 'POST required.';
    } elseif ($configured === '' || !hash_equals($configured, $provided)) {
        $status = 403;
        $message = 'Invalid webhook token.';
    } else {
        try {
            $payload = json_decode((string) file_get_contents('php://input'), true, 32, JSON_THROW_ON_ERROR);
            $version = is_array($payload) ? (string) ($payload['push_data']['tag'] ?? '') : '';
            if (!moddhosting_valid_version($version)) {
                throw new \InvalidArgumentException('Docker Hub payload did not contain a valid tag.');
            }
            if (!str_starts_with($version, 'v')) {
                $message = 'Non-v tag ignored.';
            } else {
                foreach (moddhosting_pull_all($version) as $result) {
                    if (isset($result['error'])) {
                        throw new \RuntimeException('One or more controllers failed to pull the image.');
                    }
                }
            }
        } catch (\Throwable $error) {
            $status = 502;
            $message = $error->getMessage();
        }
    }
    http_response_code($status);
    return [
        'pagetitle' => 'Docker image webhook',
        'templatefile' => 'webhook',
        'requirelogin' => false,
        'forcessl' => true,
        'vars' => ['message' => $message],
    ];
}

function moddhosting_overview_page(): void
{
    $client = moddhosting_addon_client();
    $health = $client->request('GET', '/v1/health');
    $info = $client->request('GET', '/v1/info');
    echo '<h2>Controller overview</h2><table class="table table-striped"><tbody>';
    moddhosting_row('Health', (string) ($health['status'] ?? 'unknown'));
    foreach ([
        'Version' => 'version',
        'Build commit' => 'commit',
        'Build date' => 'build_date',
        'Docker API' => 'docker_api_version',
        'ZFS prefix' => 'zfs_prefix',
        'State path' => 'services_dir',
        'Caddy service path' => 'caddy_service_config_dir',
        'Traffic drain' => 'traffic_drain',
        'Metrics' => 'metrics_provider',
    ] as $label => $key) {
        moddhosting_row($label, (string) ($info[$key] ?? 'unknown'));
    }
    foreach (($info['service_counts'] ?? []) as $state => $count) {
        moddhosting_row(ucfirst((string) $state), (string) $count);
    }
    echo '</tbody></table>';
}

/** @param array<string, mixed> $vars */
function moddhosting_services_page(array $vars): void
{
	$server = moddhosting_selected_server();
	$client = moddhosting_client_from_server($server);
	$services = $client->request('GET', '/v1/services')['services'] ?? [];
	$versions = $client->request('GET', '/v1/image/versions')['versions'] ?? [];
	if ($_SERVER['REQUEST_METHOD'] === 'POST') {
		if (($_POST['action'] ?? '') !== 'bulk-upgrade') {
			throw new \InvalidArgumentException('Invalid services action.');
		}
		$targetVersion = trim((string) ($_POST['version'] ?? ''));
		if (!in_array($targetVersion, array_column($versions, 'version'), true)) {
			throw new \InvalidArgumentException('Select an image version available on this controller.');
		}
		$active = [];
		foreach ($services as $service) {
			if (($service['state'] ?? '') === 'active') {
				$active[(string) ($service['id'] ?? '')] = true;
			}
		}
		$ids = [];
		foreach ((array) ($_POST['services'] ?? []) as $id) {
			if (is_string($id) && isset($active[$id]) && !in_array($id, $ids, true)) {
				$ids[] = $id;
			}
		}
		if ($ids === []) {
			throw new \InvalidArgumentException('Select at least one active service.');
		}
		$client->request('POST', '/v1/bulk-upgrades', [
			'service_ids' => $ids,
			'version' => $targetVersion,
			'confirm_downgrade' => isset($_POST['confirm_downgrade']),
		]);
		foreach ($ids as $id) {
			moddhosting_store_image_version($id, $targetVersion);
		}
		echo '<div class="alert alert-success">Bulk upgrade queued on the controller.</div>';
		$services = $client->request('GET', '/v1/services')['services'] ?? [];
	}

	$status = trim((string) ($_GET['status'] ?? $_GET['state'] ?? ''));
	$version = trim((string) ($_GET['version'] ?? ''));
	$search = strtolower(trim((string) ($_GET['q'] ?? '')));
	$sort = (string) ($_GET['sort'] ?? '');
	$direction = ($_GET['dir'] ?? 'asc') === 'desc' ? 'desc' : 'asc';
	$statuses = [];
	$serviceVersions = [];
	foreach ($services as $service) {
		$statuses[] = (string) ($service['state'] ?? '');
		$serviceVersions[] = (string) ($service['version'] ?? '');
	}
	$statuses = array_values(array_unique(array_filter($statuses, static fn(string $value): bool => $value !== '')));
	$serviceVersions = array_values(array_unique(array_filter($serviceVersions, static fn(string $value): bool => $value !== '')));
	sort($statuses, SORT_NATURAL | SORT_FLAG_CASE);
	sort($serviceVersions, SORT_NATURAL | SORT_FLAG_CASE);
	$services = array_values(array_filter($services, static function (array $service) use ($status, $version, $search): bool {
		if ($status !== '' && ($service['state'] ?? '') !== $status) {
			return false;
		}
		if ($version !== '' && ($service['version'] ?? '') !== $version) {
			return false;
		}
		$haystack = strtolower(($service['id'] ?? '') . ' ' . ($service['main_domain'] ?? '') . ' ' . ($service['staging_domain'] ?? ''));
		return $search === '' || str_contains($haystack, $search);
	}));
	moddhosting_sort_services($services, $sort, $direction);
	$emailUsage = moddhosting_email_usage(array_map(
		static fn(array $service): int => (int) substr((string) $service['id'], 6),
		$services,
	));

	$serverID = (int) $server->id;
	$filters = ['server' => $serverID, 'q' => $search, 'status' => $status, 'version' => $version, 'sort' => $sort, 'dir' => $direction];
	echo '<h2>Services — ' . moddhosting_h(moddhosting_server_name($server)) . '</h2><form method="get" class="form-inline">'
		. '<input type="hidden" name="module" value="moddhosting"><input type="hidden" name="page" value="services">'
		. '<input type="hidden" name="server" value="' . $serverID . '">'
		. '<input class="form-control" name="q" placeholder="Domain or service ID" value="' . moddhosting_h($search) . '"> '
		. '<select class="form-control" name="status"><option value="">All statuses</option>';
	foreach ($statuses as $option) {
		echo '<option value="' . moddhosting_h($option) . '"' . ($option === $status ? ' selected' : '') . '>' . moddhosting_h($option) . '</option>';
	}
	echo '</select> <select class="form-control" name="version"><option value="">All versions</option>';
	foreach ($serviceVersions as $option) {
		echo '<option value="' . moddhosting_h($option) . '"' . ($option === $version ? ' selected' : '') . '>' . moddhosting_h($option) . '</option>';
	}
	echo '</select> <button class="btn btn-default">Filter</button></form>';

	$job = $client->request('GET', '/v1/bulk-upgrades/current')['job'] ?? null;
	if (is_array($job)) {
		moddhosting_render_bulk_upgrade($job);
	}
	echo '<form method="post"><input type="hidden" name="token" value="' . moddhosting_h(generate_token('plain')) . '">'
		. '<input type="hidden" name="action" value="bulk-upgrade">'
		. '<table class="table table-striped"><thead><tr><th><input type="checkbox" class="moddhosting-select-all" aria-label="Select all active services"></th><th>ID</th>'
		. '<th>' . moddhosting_sort_link($vars['modulelink'], 'Hostname', 'hostname', $filters) . '</th>'
		. '<th>' . moddhosting_sort_link($vars['modulelink'], 'Status', 'status', $filters) . '</th><th>Deploy</th>'
		. '<th>' . moddhosting_sort_link($vars['modulelink'], 'Version', 'version', $filters) . '</th><th>Running</th>'
		. '<th>' . moddhosting_sort_link($vars['modulelink'], 'Storage Size', 'storage', $filters) . '</th><th>Emails Sent This Month</th><th>Traffic</th><th>Updated</th></tr></thead>'
		. '<tfoot><tr><th><input type="checkbox" class="moddhosting-select-all" aria-label="Select all active services"></th><th colspan="10">Select all active services</th></tr></tfoot><tbody>';
	foreach ($services as $service) {
		$id = (string) $service['id'];
		$emailsSent = $emailUsage[(int) substr($id, 6)] ?? null;
		$running = count(array_filter($service['containers'] ?? [], static fn(array $item): bool => !empty($item['running'])));
		$url = $vars['modulelink'] . '&page=service&id=' . rawurlencode($id);
		$usageUrl = $vars['modulelink'] . '&page=usage&id=' . rawurlencode($id);
		$checkbox = ($service['state'] ?? '') === 'active' ? '<input type="checkbox" class="moddhosting-service-select" name="services[]" value="' . moddhosting_h($id) . '" aria-label="Select ' . moddhosting_h($id) . '">' : '';
		echo '<tr><td>' . $checkbox . '</td><td><a href="' . moddhosting_h($url) . '">' . moddhosting_h($id) . '</a>'
			. '<br><a href="' . moddhosting_h($usageUrl) . '">Usage history</a></td>'
			. '<td>' . moddhosting_h((string) ($service['main_domain'] ?? '')) . '<br><small>' . moddhosting_h((string) ($service['staging_domain'] ?? '')) . '</small></td>'
			. '<td>' . moddhosting_h((string) ($service['state'] ?? '')) . '</td>'
			. '<td>' . moddhosting_h((string) ($service['live_deploy'] ?? '')) . '</td>'
			. '<td>' . moddhosting_h((string) ($service['version'] ?? '')) . '</td>'
			. '<td>' . $running . '</td><td>' . number_format((int) ($service['dataset_used_bytes'] ?? 0)) . '</td>'
			. '<td>' . ($emailsSent === null ? '—' : number_format($emailsSent)) . '</td>'
			. '<td>' . number_format((int) ($service['metrics']['monthly_traffic_bytes'] ?? 0)) . '</td>'
			. '<td>' . moddhosting_h((string) ($service['updated_at'] ?? '')) . '</td></tr>';
	}
	echo '</tbody></table><fieldset><legend>Upgrade selected services</legend><label>Target version <select name="version" class="form-control" required>';
	foreach ($versions as $availableVersion) {
		$tag = (string) ($availableVersion['version'] ?? '');
		echo '<option value="' . moddhosting_h($tag) . '">' . moddhosting_h($tag) . '</option>';
	}
	echo '</select></label> <label><input type="checkbox" name="confirm_downgrade"> Confirm possible downgrades</label><br>'
		. '<button class="btn btn-primary">Upgrade selected</button></fieldset></form>'
		. '<script>(function(){var masters=[].slice.call(document.querySelectorAll(".moddhosting-select-all"));var boxes=[].slice.call(document.querySelectorAll(".moddhosting-service-select"));function sync(){var checked=boxes.filter(function(box){return box.checked;}).length;masters.forEach(function(master){master.checked=boxes.length>0&&checked===boxes.length;master.indeterminate=checked>0&&checked<boxes.length;master.disabled=boxes.length===0;});}masters.forEach(function(master){master.addEventListener("change",function(){boxes.forEach(function(box){box.checked=master.checked;});sync();});});boxes.forEach(function(box){box.addEventListener("change",sync);});sync();}());</script>';
	if (is_array($job) && ($job['status'] ?? '') === 'running') {
		$refresh = $vars['modulelink'] . '&page=services&' . http_build_query(array_filter($filters, static fn(mixed $value): bool => $value !== ''));
		echo '<script>setTimeout(function(){if(!document.querySelector(".moddhosting-service-select:checked")){location.href=' . json_encode($refresh, JSON_HEX_TAG | JSON_HEX_AMP | JSON_HEX_APOS | JSON_HEX_QUOT) . ';}},3000);</script>';
	}
}

/** @param list<array<string, mixed>> $services */
function moddhosting_sort_services(array &$services, string $sort, string $direction): void
{
	if (!in_array($sort, ['hostname', 'version', 'storage', 'status'], true)) {
		return;
	}
	usort($services, static function (array $left, array $right) use ($sort, $direction): int {
		if ($sort === 'storage') {
			$comparison = ((int) ($left['dataset_used_bytes'] ?? 0)) <=> ((int) ($right['dataset_used_bytes'] ?? 0));
		} else {
			$key = ['hostname' => 'main_domain', 'version' => 'version', 'status' => 'state'][$sort];
			$comparison = strnatcasecmp((string) ($left[$key] ?? ''), (string) ($right[$key] ?? ''));
		}
		if ($comparison === 0) {
			$comparison = strnatcasecmp((string) ($left['id'] ?? ''), (string) ($right['id'] ?? ''));
		}
		return $direction === 'desc' ? -$comparison : $comparison;
	});
}

/** @param array<string, int|string> $filters */
function moddhosting_sort_link(string $moduleLink, string $label, string $column, array $filters): string
{
	$current = (string) ($filters['sort'] ?? '');
	$currentDirection = (string) ($filters['dir'] ?? 'asc');
	$filters['sort'] = $column;
	$filters['dir'] = $current === $column && $currentDirection === 'asc' ? 'desc' : 'asc';
	$url = $moduleLink . '&page=services&' . http_build_query(array_filter($filters, static fn(mixed $value): bool => $value !== ''));
	$arrow = $current === $column ? ($currentDirection === 'asc' ? ' ▲' : ' ▼') : '';
	return '<a href="' . moddhosting_h($url) . '">' . moddhosting_h($label . $arrow) . '</a>';
}

/** @param array<string, mixed> $job */
function moddhosting_render_bulk_upgrade(array $job): void
{
	echo '<h3>Bulk upgrade — ' . moddhosting_h((string) ($job['status'] ?? 'unknown')) . '</h3><p>Failures: ' . (int) ($job['failure_count'] ?? 0) . ' / 3';
	if (($job['cancellation_reason'] ?? '') !== '') {
		echo ' — ' . moddhosting_h((string) $job['cancellation_reason']);
	}
	echo '</p><table class="table"><thead><tr><th>Service</th><th>Target</th><th>Status</th><th>Error</th></tr></thead><tbody>';
	foreach ((array) ($job['items'] ?? []) as $item) {
		if (!is_array($item)) {
			continue;
		}
		$itemStatus = (string) ($item['status'] ?? 'unknown');
		$class = $itemStatus === 'succeeded' ? 'text-success' : (in_array($itemStatus, ['failed', 'cancelled'], true) ? 'text-danger' : '');
		echo '<tr><td>' . moddhosting_h((string) ($item['service_id'] ?? '')) . '</td><td>' . moddhosting_h((string) ($item['version'] ?? ''))
			. '</td><td class="' . $class . '">' . moddhosting_h($itemStatus) . '</td><td>' . moddhosting_h((string) ($item['error'] ?? '')) . '</td></tr>';
	}
	echo '</tbody></table>';
}

/** @param array<string, mixed> $vars */
function moddhosting_service_page(array $vars): void
{
    $id = moddhosting_valid_id((string) ($_GET['id'] ?? ''));
    $client = moddhosting_addon_client_for_id($id);
    if ($_SERVER['REQUEST_METHOD'] === 'POST') {
        $action = (string) ($_POST['action'] ?? '');
        if ($action === 'purge' && ($_POST['confirmation'] ?? '') === 'PURGE') {
            $current = $client->request('GET', '/v1/services/' . rawurlencode($id));
            if (($current['state'] ?? '') !== 'terminated') {
                throw new \RuntimeException('Service must still be terminated before purging.');
            }
            $client->request('DELETE', '/v1/services/' . rawurlencode($id));
            echo '<div class="alert alert-success">Service data permanently purged.</div>';
            return;
        } elseif ($action === 'upgrade') {
            $version = trim((string) ($_POST['version'] ?? ''));
            $client->request('POST', '/v1/services/' . rawurlencode($id) . '/upgrade', [
                'version' => $version,
                'confirm_downgrade' => isset($_POST['confirm_downgrade']),
            ]);
            moddhosting_store_image_version($id, $version);
            echo '<div class="alert alert-success">Upgrade accepted.</div>';
        } else {
            throw new \RuntimeException('Confirmation text did not match.');
        }
    }
    $service = $client->request('GET', '/v1/services/' . rawurlencode($id));
    $serviceId = (int) substr($id, 6);
    $service['metrics']['email_sends'] = moddhosting_email_usage([$serviceId])[$serviceId] ?? null;
    $versions = $client->request('GET', '/v1/image/versions')['versions'] ?? [];
    $usageUrl = $vars['modulelink'] . '&page=usage&id=' . rawurlencode($id);
    echo '<h2>' . moddhosting_h($id) . '</h2><p><a href="' . moddhosting_h($usageUrl) . '">Usage history</a></p>'
        . '<pre>' . moddhosting_h(json_encode($service, JSON_PRETTY_PRINT | JSON_UNESCAPED_SLASHES)) . '</pre>';
    $token = generate_token('plain');
    if (($service['state'] ?? '') === 'active') {
        echo '<h3>Upgrade or downgrade</h3><form method="post"><input type="hidden" name="token" value="' . moddhosting_h($token) . '">'
            . '<input type="hidden" name="action" value="upgrade"><select name="version" class="form-control">';
        foreach ($versions as $version) {
            $tag = (string) ($version['version'] ?? '');
            echo '<option value="' . moddhosting_h($tag) . '"' . ($tag === ($service['version'] ?? '') ? ' selected' : '') . '>' . moddhosting_h($tag) . '</option>';
        }
        echo '</select><label><input type="checkbox" name="confirm_downgrade"> I confirm this may be a downgrade and compatibility is not guaranteed.</label><br>'
            . '<button class="btn btn-primary">Deploy version</button></form>';
    }
    if (($service['state'] ?? '') === 'terminated') {
        echo '<h3>Delete / purge permanently</h3><p>This destroys the ZFS dataset and cannot be undone. Type PURGE.</p>'
            . '<form method="post"><input type="hidden" name="token" value="' . moddhosting_h($token) . '"><input type="hidden" name="action" value="purge">'
            . '<input name="confirmation" class="form-control" autocomplete="off"><button class="btn btn-danger">Permanently purge service</button></form>';
    }
}

function moddhosting_addon_client(): ApiClient
{
    $server = Capsule::table('tblservers')->where('type', 'moddhosting')->where('active', 1)->orderBy('id')->first();
    if (!$server) {
        throw new \RuntimeException('No active Modd Hosting server is configured.');
    }
    return moddhosting_client_from_server($server);
}

/** @return iterable<object> */
function moddhosting_servers(): iterable
{
	return Capsule::table('tblservers')->where('type', 'moddhosting')->orderBy('id')->get();
}

function moddhosting_selected_server(): object
{
	$selected = trim((string) ($_GET['server'] ?? ''));
	$query = Capsule::table('tblservers')->where('type', 'moddhosting');
	if ($selected !== '') {
		if (preg_match('/^[1-9][0-9]*$/D', $selected) !== 1) {
			throw new \InvalidArgumentException('Invalid controller server.');
		}
		$query->where('id', (int) $selected);
	}
	$server = $query->orderBy('id')->first();
	if (!$server) {
		throw new \RuntimeException('No matching Modd Hosting server is configured.');
	}
	return $server;
}

function moddhosting_server_name(object $server): string
{
	return trim((string) ($server->name ?? '')) ?: trim((string) ($server->hostname ?: $server->ipaddress));
}

function moddhosting_addon_client_for_id(string $id, int $timeout = 125): ApiClient
{
    $serviceId = (int) substr($id, 6);
    $server = Capsule::table('tblhosting')
        ->join('tblservers', 'tblservers.id', '=', 'tblhosting.server')
        ->where('tblhosting.id', $serviceId)
        ->where('tblservers.type', 'moddhosting')
        ->select('tblservers.*')
        ->first();
    if (!$server) {
        throw new \RuntimeException('WHMCS service or controller server was not found.');
    }
    return moddhosting_client_from_server($server, $timeout);
}

function moddhosting_client_from_server(object $server, int $timeout = 125): ApiClient
{
    $host = trim((string) ($server->hostname ?: $server->ipaddress));
    if ($host === '') {
        throw new \RuntimeException('Controller hostname is missing.');
    }
    return ApiClient::forController('https://' . $host . ':' . ((int) $server->port ?: 443), decrypt((string) $server->password), $timeout);
}

function moddhosting_valid_id(string $id): string
{
    if (preg_match('/^whmcs-[1-9][0-9]*$/', $id) !== 1) {
        throw new \InvalidArgumentException('Invalid service ID.');
    }
    return $id;
}

function moddhosting_store_image_version(string $id, string $version): void
{
    Capsule::table('mod_moddhosting_services')->updateOrInsert(
        ['service_id' => (int) substr(moddhosting_valid_id($id), 6)],
        ['image_version' => $version],
    );
}

function moddhosting_nav(string $moduleLink): string
{
	$html = '<p><a class="btn btn-default" href="' . moddhosting_h($moduleLink . '&page=overview') . '">Overview</a> ';
	foreach (moddhosting_servers() as $server) {
		$url = $moduleLink . '&page=services&server=' . (int) $server->id;
		$html .= '<a class="btn btn-default" href="' . moddhosting_h($url) . '">Services — ' . moddhosting_h(moddhosting_server_name($server)) . '</a> ';
	}
	$html .= '<a class="btn btn-default" href="' . moddhosting_h($moduleLink . '&page=images') . '">Docker images</a> ';
    return $html . '</p>';
}

function moddhosting_row(string $label, string $value): void
{
    echo '<tr><th>' . moddhosting_h($label) . '</th><td>' . moddhosting_h($value) . '</td></tr>';
}

function moddhosting_h(string $value): string
{
    return htmlspecialchars($value, ENT_QUOTES | ENT_SUBSTITUTE, 'UTF-8');
}
