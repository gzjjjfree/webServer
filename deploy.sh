#!/bin/bash
# chmod +x deploy.sh

# 任一命令失败立即终止，避免留下半部署状态
set -euo pipefail

# 安全加固：收紧默认 umask，脚本内新建文件/目录默认仅属主可访问，
# 防止含 VLESS UUID 的配置文件（v5_conf.json、client/config.json）
# 以 644 全局可读权限落盘（多用户主机上任何本地用户可读走凭据）
umask 077

# sed -i 's/\r//' ./deploy.sh

# ==============================================================
# 问题1：运行开始后的前期准备提醒
# ==============================================================
echo "======================================================="
echo "请先进行前期准备："
echo "1、必须先申请域名。不然后期自行配置。"
echo "2、域名强烈建议由 Cloudflare 进行 CDN 代理，如果是 CDN 代理的话，请先申请长期证书放在 deploy.sh 同目录的 certs 目录下，并在 Cloudflare 上建立好 works 应用，代码是本项目的 ECH.works 文件，works 必须使用自定义域名。"
echo "======================================================="
read -p "是否已完成以上准备工作？(输入 y 继续运行，输入 n 去做准备工作): " READY_CHOICE
if [[ "$READY_CHOICE" != "y" && "$READY_CHOICE" != "Y" ]]; then
    echo "请完成准备工作后再运行本脚本，脚本已退出。"
    exit 0
fi
echo

# --- 配置区 ---
# 脚本所在目录（用于定位脚本同目录下的 certs 等可选资源，避免依赖当前工作目录）
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
BASE_DIR="/usr/local/myserver"
WEBSERVER_DIR="$BASE_DIR/webServer"
V5RESULT_DIR="$BASE_DIR/v5-result"

# GitHub 仓库路径 (格式: 用户名/仓库名)
REPO_WEBSERVER="gzjjjfree/webServer"
REPO_V5RESULT="gzjjjfree/v5-result"

# --- 环境检查 ---
if [ "$EUID" -ne 0 ]; then
  echo "请以 root 权限运行此脚本 (使用 sudo)";
  exit 1
fi

# jq 用于解析 GitHub API 的 JSON 响应（比 grep/cut 健壮）
if ! command -v jq >/dev/null 2>&1; then
    echo "错误: 缺少 jq，请先安装 (Debian/Ubuntu: apt-get install -y jq; CentOS/RHEL: yum install -y jq)" >&2
    exit 1
fi

ARCH=$(uname -m)
case $ARCH in
    x86_64)  TARGET_ARCH="amd64" ;;
    aarch64|arm64) TARGET_ARCH="arm64" ;;
    *) echo "暂不支持的架构: $ARCH"; exit 1 ;;
esac

# --- 域名格式校验 ---
# 校验单个域名（FQDN）：每个标签为 1-63 位字母数字/连字符（不能以连字符开头/结尾），
# 至少两个标签（必须含点，ACME 签发证书要求可解析的公网域名），总长不超过 253。
# 非法域名若写入 servers 白名单，会导致直连模式下所有 TLS 握手被拒、服务静默不可用；
# 同时防止引号等特殊字符破坏生成的 JSON 结构
validate_domain() {
    local domain="$1"
    [[ "$domain" =~ ^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)+$ ]] || return 1
    (( ${#domain} <= 253 )) || return 1
    return 0
}

# 校验并归一化单个域名（去空白、转小写，服务端白名单比较大小写不敏感），
# 非法即报错退出；成功后将结果写入全局变量 VALIDATED_DOMAIN
validate_domain_or_exit() {
    local raw="$1" label="$2"
    VALIDATED_DOMAIN="$(printf '%s' "$raw" | tr -d '[:space:]' | tr '[:upper:]' '[:lower:]')"
    if [ -z "$VALIDATED_DOMAIN" ]; then
        echo "错误: $label 不能为空" >&2
        exit 1
    fi
    if ! validate_domain "$VALIDATED_DOMAIN"; then
        echo "错误: $label [$raw] 格式非法：应为字母数字与连字符组成的标签、以点分隔的域名（如 example.com），不能含空格/引号/协议头" >&2
        exit 1
    fi
}

# 校验并归一化 WebSocket 转发路径（空输入默认 /ws），成功后写入全局变量 WS_PATH。
# 规则与 webServer 的 Config.validate 对 isWs 的校验一致：必须以 / 开头、
# 不以 / 结尾、不含空格/引号等破坏 JSON 结构的字符。
# 该路径会同时写入 server_conf.json 的 isWs、v5_conf.json 与客户端 config.json
# 的 wsSettings.path——webServer 对 isWs 路径透传转发，后端 V2Ray 按完整路径
# 匹配，三处不一致会导致 WebSocket 连接静默失败
validate_ws_path_or_exit() {
    local raw="$1"
    WS_PATH="$(printf '%s' "$raw" | tr -d '[:space:]')"
    [ -z "$WS_PATH" ] && WS_PATH="/ws"
    WS_PATH="/${WS_PATH#/}"   # 确保以 / 开头
    WS_PATH="${WS_PATH%/}"    # 去掉结尾的 /
    if [ -z "$WS_PATH" ] || [ "$WS_PATH" = "/" ]; then
        echo "错误: WebSocket 转发路径 [$raw] 非法：必须以 / 开头且不以 / 结尾（如 /ws）" >&2
        exit 1
    fi
    if [[ "$WS_PATH" =~ [^A-Za-z0-9/_-] ]]; then
        echo "错误: WebSocket 转发路径 [$raw] 含非法字符：仅允许字母、数字、/、_、-" >&2
        exit 1
    fi
}

# --- IP 地址格式校验 ---
# addrIP 写入客户端配置的 vnext.address，必须是裸 IPv4 或 IPv6 地址；
# 非法值（域名、带端口、残缺地址）会导致客户端连接失败且难以排查。
# IPv6 正则覆盖：完整/压缩记法（::）、前导/尾随 ::、IPv4 映射记法
IPv6_RE='^(([0-9a-fA-F]{1,4}:){7}[0-9a-fA-F]{1,4}|([0-9a-fA-F]{1,4}:){1,7}:|([0-9a-fA-F]{1,4}:){1,6}:[0-9a-fA-F]{1,4}|([0-9a-fA-F]{1,4}:){1,5}(:[0-9a-fA-F]{1,4}){1,2}|([0-9a-fA-F]{1,4}:){1,4}(:[0-9a-fA-F]{1,4}){1,3}|([0-9a-fA-F]{1,4}:){1,3}(:[0-9a-fA-F]{1,4}){1,4}|([0-9a-fA-F]{1,4}:){1,2}(:[0-9a-fA-F]{1,4}){1,5}|[0-9a-fA-F]{1,4}:((:[0-9a-fA-F]{1,4}){1,6})|:((:[0-9a-fA-F]{1,4}){1,7}|:)|::(ffff(:0{1,4}){0,1}:){0,1}((25[0-5]|(2[0-4]|1{0,1}[0-9]){0,1}[0-9])\.){3}(25[0-5]|(2[0-4]|1{0,1}[0-9]){0,1}[0-9])|([0-9a-fA-F]{1,4}:){1,4}:((25[0-5]|(2[0-4]|1{0,1}[0-9]){0,1}[0-9])\.){3}(25[0-5]|(2[0-4]|1{0,1}[0-9]){0,1}[0-9]))$'

validate_ip() {
    local ip="$1"
    # IPv4：四段十进制，逐段校验 0-255（10# 前缀强制十进制，避免 085 被当八进制）
    if [[ "$ip" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]]; then
        local IFS='.'
        local -a octets
        read -ra octets <<< "$ip"
        local o
        for o in "${octets[@]}"; do
            (( 10#$o > 255 )) && return 1
        done
        return 0
    fi
    # IPv6：匹配标准正则
    [[ "$ip" =~ $IPv6_RE ]]
}

# 校验并归一化 IP 地址（去空白、剥离可选的 [] 包裹），非法即报错退出；
# 成功后将结果写入全局变量 VALIDATED_IP
validate_ip_or_exit() {
    local raw="$1"
    local ip
    ip="$(printf '%s' "$raw" | tr -d '[:space:]')"
    ip="${ip#[}"; ip="${ip%]}"
    if [ -z "$ip" ]; then
        echo "错误: 服务器 IP 地址不能为空" >&2
        exit 1
    fi
    if ! validate_ip "$ip"; then
        echo "错误: 服务器 IP 地址 [$raw] 格式非法：应为 IPv4（如 1.2.3.4）或 IPv6（如 2001:db8::1）地址，不能是域名或带端口" >&2
        exit 1
    fi
    VALIDATED_IP="$ip"
}

# ==============================================================
# CDN 模式防火墙加固（README 前置条件第 5 条）：将 80/443 限制为仅接受
# Cloudflare 官方 IP 段，拒绝其余所有入站连接。
# 纵深防御：应用层 cdnOnly（CDN 模式默认启用）已在 80/443 拒绝非 CF 来源，
# 防火墙再在网络层拦截，缩小直连扫描面与 SYN flood 暴露面。
# 权威列表实时拉取 cloudflare.com/ips-v4 / ips-v6；支持 ufw / firewalld /
# iptables（含 nftables 后端 iptables-nft）；未检测到支持的工具时打印手动
# 配置指引。任何失败仅告警、不阻断部署（应用层 cdnOnly 仍兜底）
# ==============================================================
setup_cf_firewall() {
    local v4 v6 cidr ok
    if ! v4=$(curl "${CURL_OPTS[@]}" -sSf "https://www.cloudflare.com/ips-v4"); then
        echo "警告: 拉取 Cloudflare IPv4 网段失败，跳过防火墙配置（应用层 cdnOnly 仍兜底）" >&2
        return 0
    fi
    v6=$(curl "${CURL_OPTS[@]}" -sSf "https://www.cloudflare.com/ips-v6" 2>/dev/null || true)

    # ufw：先删除已有 80/443 放行规则（若有），再逐 CF 网段添加放行；ufw 规则自动持久化
    if command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | grep -q "Status: active"; then
        echo "检测到 ufw（active），配置 80/443 仅放行 Cloudflare IP 段..."
        ufw delete allow 80/tcp >/dev/null 2>&1 || true
        ufw delete allow 443/tcp >/dev/null 2>&1 || true
        for cidr in $v4 $v6; do
            if ! ufw allow proto tcp from "$cidr" to any port 80,443 >/dev/null 2>&1; then
                echo "警告: ufw 添加规则失败: $cidr" >&2
            fi
        done
        echo "ufw 配置完成（自动持久化）"
        return 0
    fi

    # firewalld：删除已有 http/https 服务放行（若有），逐 CF 网段添加 rich rule 并 reload；
    # --permanent 自动持久化
    if command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state >/dev/null 2>&1; then
        echo "检测到 firewalld（running），配置 80/443 rich rule 仅放行 Cloudflare IP 段..."
        firewall-cmd --permanent --remove-service=http >/dev/null 2>&1 || true
        firewall-cmd --permanent --remove-service=https >/dev/null 2>&1 || true
        for cidr in $v4; do
            ok=0
            firewall-cmd --permanent --add-rich-rule="rule family=ipv4 source address=$cidr port port=80 protocol=tcp accept" >/dev/null 2>&1 || ok=1
            firewall-cmd --permanent --add-rich-rule="rule family=ipv4 source address=$cidr port port=443 protocol=tcp accept" >/dev/null 2>&1 || ok=1
            if [ "$ok" -eq 1 ]; then echo "警告: firewalld rich rule 添加失败: $cidr" >&2; fi
        done
        for cidr in $v6; do
            ok=0
            firewall-cmd --permanent --add-rich-rule="rule family=ipv6 source address=$cidr port port=80 protocol=tcp accept" >/dev/null 2>&1 || ok=1
            firewall-cmd --permanent --add-rich-rule="rule family=ipv6 source address=$cidr port port=443 protocol=tcp accept" >/dev/null 2>&1 || ok=1
            if [ "$ok" -eq 1 ]; then echo "警告: firewalld rich rule 添加失败: $cidr" >&2; fi
        done
        if ! firewall-cmd --reload >/dev/null 2>&1; then
            echo "警告: firewalld reload 失败，请手动检查规则状态" >&2
            return 0
        fi
        echo "firewalld 配置完成（已持久化）"
        return 0
    fi

    # iptables（含 nftables 后端 iptables-nft）：自定义 CF_ONLY 链，CF 网段 RETURN、
    # 其余 DROP；INPUT 链顶部插入跳转（-I），优先于既有 ACCEPT 规则生效。
    # -C 先探测跳转规则是否已存在，保证幂等（重复运行不叠加）
    if command -v iptables >/dev/null 2>&1; then
        echo "检测到 iptables，配置 CF_ONLY 链（80/443 仅放行 Cloudflare IP 段）..."
        local v4ok=0 v6ok=0
        if iptables -N CF_ONLY >/dev/null 2>&1 || iptables -F CF_ONLY >/dev/null 2>&1; then
            for cidr in $v4; do
                iptables -A CF_ONLY -s "$cidr" -p tcp -m multiport --dports 80,443 -j RETURN >/dev/null 2>&1 || v4ok=1
            done
            iptables -A CF_ONLY -p tcp -m multiport --dports 80,443 -j DROP >/dev/null 2>&1 || v4ok=1
            iptables -C INPUT -p tcp -m multiport --dports 80,443 -j CF_ONLY >/dev/null 2>&1 || \
                iptables -I INPUT -p tcp -m multiport --dports 80,443 -j CF_ONLY >/dev/null 2>&1 || v4ok=1
        else
            v4ok=1
        fi
        if [ -n "$v6" ] && command -v ip6tables >/dev/null 2>&1; then
            if ip6tables -N CF_ONLY >/dev/null 2>&1 || ip6tables -F CF_ONLY >/dev/null 2>&1; then
                for cidr in $v6; do
                    ip6tables -A CF_ONLY -s "$cidr" -p tcp -m multiport --dports 80,443 -j RETURN >/dev/null 2>&1 || v6ok=1
                done
                ip6tables -A CF_ONLY -p tcp -m multiport --dports 80,443 -j DROP >/dev/null 2>&1 || v6ok=1
                ip6tables -C INPUT -p tcp -m multiport --dports 80,443 -j CF_ONLY >/dev/null 2>&1 || \
                    ip6tables -I INPUT -p tcp -m multiport --dports 80,443 -j CF_ONLY >/dev/null 2>&1 || v6ok=1
            else
                v6ok=1
            fi
        fi
        if [ "$v4ok" -eq 1 ] || [ "$v6ok" -eq 1 ]; then
            echo "警告: iptables 规则添加存在失败项，请手动检查（iptables -L INPUT -n / iptables -L CF_ONLY -n）" >&2
        fi
        # 持久化：依次尝试常见方式（Debian netfilter-persistent / RHEL iptables-services）；
        # 均失败则告警规则重启后丢失
        if command -v netfilter-persistent >/dev/null 2>&1 && netfilter-persistent save >/dev/null 2>&1; then
            echo "iptables 规则已持久化（netfilter-persistent）"
        elif service iptables save >/dev/null 2>&1; then
            echo "iptables 规则已持久化（iptables save）"
        else
            echo "警告: 无法自动持久化 iptables 规则（重启后将丢失），请手动配置持久化（netfilter-persistent / iptables-services 等）" >&2
        fi
        return 0
    fi

    echo "警告: 未检测到支持的防火墙工具（ufw / firewalld / iptables），请手动将 80/443 限制为仅接受 Cloudflare IP 段：" >&2
    echo "  权威列表: https://www.cloudflare.com/ips-v4 与 https://www.cloudflare.com/ips-v6" >&2
    echo "  （应用层 cdnOnly 默认启用已拒绝非 CF 来源，但仍建议配置防火墙）" >&2
    return 0
}

echo "检测到系统架构为: $TARGET_ARCH";
echo

# --- 创建目录 ---
echo "正在准备目录结构...";
echo
mkdir -p "$WEBSERVER_DIR/html/windows/result"
mkdir -p "$WEBSERVER_DIR/html/android"
mkdir -p "$WEBSERVER_DIR/client"
mkdir -p "$V5RESULT_DIR"

# --- 下载函数 ---
# curl 统一安全选项（供应链加固）：
#   --proto '=https'        仅允许 https 协议
#   --proto-redir '=https'  重定向目标同样只允许 https，防止被重定向降级到明文 http
#   --retry 3 --retry-delay 2  瞬时网络错误自动重试最多 3 次
CURL_OPTS=(--proto '=https' --proto-redir '=https' --retry 3 --retry-delay 2)

# 从 checksums 文件中提取指定文件名的期望 SHA256。
# 兼容常见格式："hash  文件名"、"hash *文件名"（二进制模式标记）、
# "hash  ./文件名"（带路径前缀）、CRLF 行尾；输出统一转小写便于比较
checksums_expected() {
    local sumfile="$1" name="$2"
    awk -v name="$name" '
        {
            for (i = 2; i <= NF; i++) {
                f = $i
                sub(/\r$/, "", f)
                sub(/^\*/, "", f)
                sub(/^\.\//, "", f)
                if (f == name) { print tolower($1); exit }
            }
        }
    ' "$sumfile"
}

download_file() {
    local repo=$1
    local pattern=$2
    local output=$3
    local url=$4
    # 第 5 个可选参数：传 "exec" 时校验通过后赋予执行权限。
    # 仅二进制产物需要；geosite.dat、result.json 等数据文件不加执行位
    local make_exec="${5:-}"

    local download_url="$url"
    local expected_sha=""        # 来自 GitHub API 资产 digest 字段的期望 SHA256
    local checksums_url=""       # release 附带的 checksums 文件地址（若有）

    # 判断是 GitHub API 还是直接下载链接
    if [[ "$url" == *"api.github.com"* ]]; then
        local target_url="${url/\$repo/$repo}"

        # 1. 用 jq 解析 API 获取下载地址（取第一个匹配项，避免管道 SIGPIPE 问题）。
        #    匹配目标资产时排除 checksum 类资产，避免把校验和文件误认成二进制；
        #    同时取出 GitHub 为该资产计算的 digest 字段（sha256:...），
        #    它随 API 响应一同下发，可作为下载完整性的比对基准
        local api_json asset digest
        api_json=$(curl "${CURL_OPTS[@]}" -sSf "$target_url")
        asset=$(printf '%s' "$api_json" | jq -r --arg pat "$pattern" '
            [.assets[]
             | select((.name | test($pat; "i"))
                      and (.name | test("checksum|sha256"; "i") | not))][0]
            | if . == null then "" else (.browser_download_url + "\t" + (.digest // "")) end')

        if [ -z "$asset" ]; then
            echo "错误: 无法在 $repo 中找到匹配 $pattern 的发布包" >&2
            return 1
        fi
        download_url="${asset%%$'\t'*}"
        digest="${asset##*$'\t'}"
        [[ "$digest" == sha256:* ]] && expected_sha="${digest#sha256:}"

        # 查找 release 附带的 checksums 文件（如 checksums.txt / SHA256SUMS / *.sha256）
        checksums_url=$(printf '%s' "$api_json" | jq -r '
            [.assets[] | select(.name | test("checksum|sha256"; "i"))][0].browser_download_url // ""')
    fi

    # 2. 执行下载（-f 让 HTTP 错误码直接失败）。
    #    先下载到 ${output}.tmp 临时文件，校验通过后才替换目标路径：
    #    网络中断/校验失败不会在目标路径留下半截文件
    #    （set -e 退出时仅残留 .tmp，不影响目标路径的既有内容）
    local tmp_output="${output}.tmp"
    curl "${CURL_OPTS[@]}" -sSfL -o "$tmp_output" "$download_url"

    # 3. SHA256 完整性校验（供应链加固）：二进制将以 root 运行，
    #    仓库/release 被入侵或传输被篡改时必须拒绝部署。
    #    校验优先级：a. release 附带的 checksums 文件；b. GitHub API 的 digest 字段；
    #    c. 两者皆无则打印警告并继续（风险留痕，不阻断部署）。
    #    校验失败立即删除临时文件并退出，绝不落地未通过校验的二进制
    local actual_sha expected
    actual_sha=$(sha256sum "$tmp_output" | cut -d' ' -f1)

    if [ -n "$checksums_url" ]; then
        local sumfile="${tmp_output}.sha256"
        if ! curl "${CURL_OPTS[@]}" -sSfL -o "$sumfile" "$checksums_url"; then
            echo "错误: 下载 checksums 文件失败: $checksums_url" >&2
            rm -f "$tmp_output" "$sumfile"
            exit 1
        fi
        expected=$(checksums_expected "$sumfile" "$(basename "$output")")
        rm -f "$sumfile"
        if [ -z "$expected" ]; then
            echo "错误: checksums 文件中没有 $(basename "$output") 的条目，拒绝部署" >&2
            rm -f "$tmp_output"
            exit 1
        fi
        if [ "$actual_sha" != "$expected" ]; then
            echo "错误: $(basename "$output") SHA256 校验失败（checksums 文件），文件可能被篡改！" >&2
            echo "  期望: $expected" >&2
            echo "  实际: $actual_sha" >&2
            rm -f "$tmp_output"
            exit 1
        fi
        echo "  SHA256 校验通过（release checksums 文件）"
    elif [ -n "$expected_sha" ]; then
        if [ "$actual_sha" != "$expected_sha" ]; then
            echo "错误: $(basename "$output") SHA256 校验失败（GitHub API digest），文件可能被篡改！" >&2
            echo "  期望: $expected_sha" >&2
            echo "  实际: $actual_sha" >&2
            rm -f "$tmp_output"
            exit 1
        fi
        echo "  SHA256 校验通过（GitHub API digest）"
    else
        echo "  警告: release 未附带 checksums 文件且 API 无 digest，无法校验 $(basename "$output") 的完整性" >&2
    fi

    # 4. 校验通过，临时文件原子替换目标路径；
    #    记录 SHA256 便于供应链审计与问题追溯；
    #    仅当调用方声明 exec（二进制产物）时才赋予执行权限，
    #    数据文件（geosite.dat、result.json）不加执行位
    mv "$tmp_output" "$output"
    echo "  SHA256($(basename "$output")): $actual_sha"
    if [ "$make_exec" = "exec" ]; then
        chmod +x "$output"
    fi
}

# --- 执行部署 ---

echo "开始部署服务器组件...";
echo

# 定义 API 模板
API_URL='https://api.github.com/repos/$repo/releases/latest'

# 1. 部署 webServer
# 按 TARGET_ARCH 匹配 release 资产名（锚定正则，避免 "webServer" 前缀误匹配
# webServer-linux-arm64 等其他架构产物）：
#   amd64 → webServer（历史资产名，兼容仅含 amd64 产物的旧 release）
#   arm64 → webServer-linux-arm64（release.yml matrix 新增产物）
# 匹配不到时 download_file 明确报错并退出（set -e 终止部署），
# 杜绝把 amd64 二进制部署到 ARM 机器导致启动即退出
case "$TARGET_ARCH" in
    amd64) WEB_PATTERN='^webServer$' ;;
    arm64) WEB_PATTERN='^webServer-linux-arm64$' ;;
    *) echo "错误: 不支持的架构 $TARGET_ARCH" >&2; exit 1 ;;
esac
download_file "$REPO_WEBSERVER" "$WEB_PATTERN" "$WEBSERVER_DIR/webServer" "$API_URL" "exec"
# 显式设为 755：脚本开头 umask 077 使下载文件默认 600，download_file 的
# chmod +x 仅追加执行位（得到 700），systemd 以 webserver 用户执行时可能因
# 权限不足报 Permission denied（status=203/EXEC），显式 755 杜绝该问题
chmod 755 "$WEBSERVER_DIR/webServer"
echo "webServer 已部署";
echo

# 2. 部署 v5-result
# 按 TARGET_ARCH 匹配 release 资产名（锚定正则，与 webServer 资产匹配规则一致）：
# v5-result release 资产命名为 v5-result-<os>-<arch>[.exe]，jq test() 为子串匹配，
# 不锚定时若 release 存在 v5-result-linux-amd64-debug 等变体资产，[0] 可能取到错误文件；
# 匹配不到时 download_file 明确报错并退出（set -e 终止部署）
download_file "$REPO_V5RESULT" "^v5-result-linux-${TARGET_ARCH}$" "$V5RESULT_DIR/v5-result" "$API_URL" "exec"
# 显式 755：umask 077 下下载文件默认 600，chmod +x 仅得 700，
# 与 webServer 同理显式收紧为 755，避免 webserver 用户执行时 Permission denied
chmod 755 "$V5RESULT_DIR/v5-result"
echo "v5-result 已部署";
echo

# 3. 部署 v5-result-windows（锚定 .exe 后缀，正则中 . 需转义为 \.）
download_file "$REPO_V5RESULT" "^v5-result-windows-${TARGET_ARCH}\.exe$" "$WEBSERVER_DIR/html/windows/v5-result-windows.exe" "$API_URL" "exec"
# 显式 755：同上，避免 umask 077 导致的权限不足（该文件供 Windows 客户端下载，
# 755 也保证任意用户可经 webServer 静态目录下载）
chmod 755 "$WEBSERVER_DIR/html/windows/v5-result-windows.exe"
echo "v5-result-windows 已部署";
echo

# 4. 部署 v5-result-android（Android 客户端文件放 html/android/，不与 Windows 客户端混放；
# 该资产仅提供 arm64 构建，锚定精确匹配）
download_file "$REPO_V5RESULT" "^v5-result-android-arm64$" "$WEBSERVER_DIR/html/android/v5-result-android" "$API_URL" "exec"
# 显式 755：同上，避免 umask 077 导致的权限不足（供客户端下载的二进制）
chmod 755 "$WEBSERVER_DIR/html/android/v5-result-android"
echo "v5-result-android 已部署";
echo

# 5. 下载 geosite.dat
RAW_URL="https://raw.githubusercontent.com/gzjjjfree/v5-result/v5-result/geosite.dat"
download_file "$REPO_V5RESULT" "geosite" "$WEBSERVER_DIR/html/windows/geosite.dat" "$RAW_URL"
echo "geosite.dat 已下载";
echo

# 6. 下载 result.json
RAW_RESULT_URL="https://raw.githubusercontent.com/gzjjjfree/webServer/result/result.json"
download_file "$REPO_WEBSERVER" "result" "$WEBSERVER_DIR/html/windows/result/result.json" "$RAW_RESULT_URL"
echo "result.json 已下载";
echo


# ==============================================================
# 问题2：生成前端服务配置文件前的 CDN 询问逻辑
# ==============================================================
read -p "是否使用 CDN 代理？(y/n): " IS_CDN_INPUT
if [[ "$IS_CDN_INPUT" == "y" || "$IS_CDN_INPUT" == "Y" ]]; then
    USE_CDN=true
    SERVER_CONF_IS_SERVERS="false"
    SERVER_CONF_SERVERS="[]"
    # cdnOnly：代码层强制只接受 Cloudflare 官方 IP 段（80/443 校验 RemoteAddr，
    # 非 CF 来源返回 403），兜底前置条件第 5 条的防火墙配置遗漏：
    # 即使防火墙未限制，攻击者也无法直连源站绕过 CDN。默认开启（直接回车=y）
    read -p "是否启用仅 Cloudflare 访问限制 cdnOnly (y/n，默认 y): " CDN_ONLY_INPUT
    CDN_ONLY_INPUT="${CDN_ONLY_INPUT:-y}"
    if [[ "$CDN_ONLY_INPUT" == "y" || "$CDN_ONLY_INPUT" == "Y" ]]; then
        SERVER_CONF_CDN_ONLY="true"
    else
        SERVER_CONF_CDN_ONLY="false"
    fi
    # 防火墙加固（README 前置条件第 5 条）：80/443 仅放行 Cloudflare IP 段。
    # 纵深防御：应用层 cdnOnly 已拒绝非 CF 来源，防火墙再在网络层拦截。
    # 任何失败仅告警、不阻断部署（setup_cf_firewall 恒返回 0）
    read -p "是否配置防火墙仅放行 Cloudflare IP 段访问 80/443 (y/n，默认 y): " FW_INPUT
    FW_INPUT="${FW_INPUT:-y}"
    if [[ "$FW_INPUT" == "y" || "$FW_INPUT" == "Y" ]]; then
        setup_cf_firewall
    else
        echo "已跳过防火墙配置：请手动将 80/443 限制为仅接受 Cloudflare IP 段（见 README 前置条件第 5 条；应用层 cdnOnly 仍兜底）"
    fi
else
    USE_CDN=false
    SERVER_CONF_IS_SERVERS="true"
    # cdnOnly 仅 CDN 模式有效（直连模式源站本就面向公网开放，
    # 同开属矛盾配置，webServer validate() 会拒绝启动），固定为 false
    SERVER_CONF_CDN_ONLY="false"
    read -p "请输入域名 (多个域名请用英文逗号 ',' 分开): " USER_DOMAINS
    # 逐项拆分、校验并归一化域名：空项/非法格式直接报错退出，
    # 避免生成 isServers=true 但白名单为空或含非法域名的配置（启动后服务静默不可用）
    DOMAIN_LIST=()
    IFS=',' read -ra RAW_DOMAINS <<< "$USER_DOMAINS"
    for raw_domain in "${RAW_DOMAINS[@]}"; do
        validate_domain_or_exit "$raw_domain" "域名"
        DOMAIN_LIST+=("$VALIDATED_DOMAIN")
    done
    # 组装 JSON 数组（域名已通过格式校验，无引号注入风险）
    SERVER_CONF_SERVERS="["
    for i in "${!DOMAIN_LIST[@]}"; do
        [ "$i" -gt 0 ] && SERVER_CONF_SERVERS+=", "
        SERVER_CONF_SERVERS+="\"${DOMAIN_LIST[$i]}\""
    done
    SERVER_CONF_SERVERS+="]"
    # 提取第一个域名用于后面的客户端配置备用
    FIRST_DOMAIN="${DOMAIN_LIST[0]}"
fi

# ==============================================================
# WebSocket 转发路径询问：该路径会同时写入 server_conf.json 的 isWs、
# v5_conf.json 与客户端 config.json 的 wsSettings.path，三处必须一致，
# 否则 webServer 路由能匹配但后端 V2Ray 不识别路径，连接静默失败
# ==============================================================
read -p "请输入 WebSocket 转发路径 (直接回车使用默认 /ws): " WS_PATH_INPUT
validate_ws_path_or_exit "$WS_PATH_INPUT"
echo "WebSocket 转发路径: $WS_PATH"
echo

# 生成前端服务配置文件
if [ ! -f "$WEBSERVER_DIR/server_conf.json" ]; then
    cat <<EOF > "$WEBSERVER_DIR/server_conf.json"
{
  "v2rayPort": "10001",
  "getApiPort": "10002",
  "postApiPort": "10003",
  "grpcApiPort": "10004",
  "searxPort": "8080",
  "isWs": "$WS_PATH",
  "isServers": $SERVER_CONF_IS_SERVERS,
  "servers":
  $SERVER_CONF_SERVERS,
  "cdnOnly": $SERVER_CONF_CDN_ONLY,
  "acmeEmail": "",
  "apiRateLimit": 20,
  "apiRateBurst": 40
}
EOF
    echo "已生成默认 server_conf.json。";
    echo
fi

# 生成 v5 服务配置文件
# UUID 复用逻辑：v5_conf.json 已存在时必须复用文件中的 UUID，不能重新生成——
# 客户端 config.json 与服务端 v5_conf.json 必须使用同一 UUID，重新生成会导致
# 客户端认证失败；仅文件不存在时才生成新 UUID 并打印（文件已存在时打印
# "本次生成的 UUID"与文件实际内容不符，误导用户）
if [ ! -f "$V5RESULT_DIR/v5_conf.json" ]; then
    USER_UUID=$(cat /proc/sys/kernel/random/uuid)
    echo -e "本次生成的 UUID 为:  \e[1;37;44m$USER_UUID\e[0m";
    echo
    cat <<EOF > "$V5RESULT_DIR/v5_conf.json"
{
  "inbounds": [  
    {
      "tag": "v5in",
      "port": 10001,
      "listen": "127.0.0.1",
      "protocol": "vless",
      "settings": {
        "clients": [
          {
            "id": "$USER_UUID"
          }
        ],
        "decryption": "none"
      },
      "streamSettings": {
        "network": "ws",
        "security": "none", 
        "wsSettings": {
          "path": "$WS_PATH",
          "User-Agent": "ws-client"
        }
      }
    }
  ],
  "outbounds": [{
    "protocol": "freedom",
    "settings": {}
  }]
}
EOF
    echo -e "已生成 v5-result 服务端默认配置文件 \e[1;37;44mv5_conf.json\e[0m。";    
else
    # 已存在：从文件中提取现有 UUID 供后续客户端 config.json 使用，保持一致
    USER_UUID=$(jq -r '.inbounds[0].settings.clients[0].id // empty' "$V5RESULT_DIR/v5_conf.json")
    if [ -z "$USER_UUID" ]; then
        echo "错误: 无法从已存在的 $V5RESULT_DIR/v5_conf.json 提取 UUID（inbounds[0].settings.clients[0].id），请检查文件内容" >&2
        exit 1
    fi
    echo "检测到已存在的 v5_conf.json，复用其中的 UUID（不重新生成，保持与客户端配置一致）"
    echo
fi
# 安全加固：v5_conf.json 含 VLESS UUID 认证凭据，显式收紧为仅属主可读写；
# 对已存在的文件同样收紧（修复历史部署遗留的 644 全局可读权限）
chmod 600 "$V5RESULT_DIR/v5_conf.json"


# ==============================================================
# 问题3：生成 v5-result-windows 客户端配置文件前的逻辑
# ==============================================================
if [ "$USE_CDN" = true ]; then
    read -p "请输入主域名 (domain): " CLIENT_DOMAIN
    validate_domain_or_exit "$CLIENT_DOMAIN" "主域名"
    CLIENT_DOMAIN="$VALIDATED_DOMAIN"
    read -p "请输入 ECH 的自定义域名 (echdomain) 注: 不要带 "https://" 头: " CLIENT_ECH_DOMAIN
    validate_domain_or_exit "$CLIENT_ECH_DOMAIN" "ECH 自定义域名"
    CLIENT_ECH_DOMAIN="$VALIDATED_DOMAIN"
    # CDN 模式连接地址直接用域名：VLESS over WS+TLS 本身支持域名寻址，
    # 客户端解析域名到达 Cloudflare 边缘节点，TLS SNI 与 Host 头均为 CLIENT_DOMAIN。
    # 不硬编码 CF 边缘 IP（如 104.18.86.206）：CF 调整 IP 段后硬编码值即失效
    CLIENT_ADDRESS="$CLIENT_DOMAIN"
    CLIENT_ECH_CONF="\"echDohServer\": \"$CLIENT_ECH_DOMAIN\","
    ROUTING_RULE_TAG="\"balancerTag\": \"cdn-balancer-proxy\","
else
    # 非 CDN 模式，如果前面已经获取过域名，直接复用
    CLIENT_DOMAIN="$FIRST_DOMAIN"
    if [ -z "$CLIENT_DOMAIN" ]; then
        read -p "请输入主域名 (domain): " CLIENT_DOMAIN
        validate_domain_or_exit "$CLIENT_DOMAIN" "主域名"
        CLIENT_DOMAIN="$VALIDATED_DOMAIN"
    fi
    read -p "请输入服务器 IP 地址 (addrIP): " CLIENT_ADDRESS
    validate_ip_or_exit "$CLIENT_ADDRESS"
    CLIENT_ADDRESS="$VALIDATED_IP"
    CLIENT_ECH_CONF="\"echDohServer\": \"\","
    ROUTING_RULE_TAG="\"outboundTag\":  \"cdn-proxy\","
fi

# 生成 v5-result-windows 客户端配置文件
# 安全说明：config.json 中的 "id" 即 VLESS 的 UUID，是唯一认证凭据，
# 绝不能放在静态目录 html/ 下（会被 webServer 公开下载），统一生成到 client/ 目录
CLIENT_CONFIG="$WEBSERVER_DIR/client/config.json"

# 兼容旧版部署：若历史版本把 config.json 生成在静态目录 html/windows/ 下，自动迁移到 client/
if [ -f "$WEBSERVER_DIR/html/windows/config.json" ] && [ ! -f "$CLIENT_CONFIG" ]; then
    mv "$WEBSERVER_DIR/html/windows/config.json" "$CLIENT_CONFIG"
    echo "检测到旧版 config.json 位于静态目录 html/windows/ 下（含 UUID，可被公开下载），已迁移至 $CLIENT_CONFIG。"
    echo
fi

if [ ! -f "$CLIENT_CONFIG" ]; then
    cat <<EOF > "$CLIENT_CONFIG"
{
  "inbounds": [
    {
      "tag": "v5in",
      "port": 10808,
      "listen": "127.0.0.1",
      "protocol": "socks",
      "sniffing": {
        "enabled": true,
        "destOverride": [
          "http",
          "tls"
        ],
        "metadataOnly": false
      },
      "settings": {
        "auth": "noauth",
        "udp": true
      }
    }
  ],
  "outbounds": [
    {
      "tag": "cdn-proxy",
      "protocol": "vless",
      "settings": {
        "vnext": [
          {
            "address": "$CLIENT_ADDRESS",
            "port": 443,
            "users": [
              {
                "id": "$USER_UUID",
                "encryption": "none"
              }
            ]
          }
        ]
      },
      "streamSettings": {
        "network": "ws",
        "security": "tls",
        "tlsSettings": {
          "serverName": "$CLIENT_DOMAIN",                       
          $CLIENT_ECH_CONF
          "allowInsecure": false
        },
        "wsSettings": {
          "path": "$WS_PATH",
          "headers": {
            "Host": "$CLIENT_DOMAIN",
            "User-Agent": "ws-client"
          }
        }
      },
      "mux": {
        "enabled": true,
        "concurrency": 4
      }
    },
    {
      "protocol": "freedom",
      "tag": "direct"
    },
    {
      "protocol": "blackhole",
      "tag": "block"
    }
  ],
  "routing": {
    "domainStrategy": "AsIs",
    "domainMatcher": "mph",
    "balancers": [
      {
        "tag": "cdn-balancer-proxy",
        "selector": [
          "cdn-proxy"
        ],
        "strategy": {
          "type": "random"
        }
      }
    ],
    "rules": [
      {
        "type": "field",
        $ROUTING_RULE_TAG
        "domain": [
          "geosite:geolocation-!cn"
        ],
        "inboundTag": [
          "v5in"
        ]
      },
      {
        "type": "field",
        "outboundTag": "direct",
        "inboundTag": [
          "v5in"
        ]
      }
    ]
  }
}
EOF
    echo "已生成 v5-result-windows 客户端默认配置文件 $CLIENT_CONFIG（位于静态目录之外，不会被公开下载）。";
    echo
    echo -e "在客户端请根据需要修改 \e[1;37;44mconfig.json\e[0m 中的服务器地址、端口、UUID 和 TLS 设置等参数，以确保客户端能够正确连接到服务器。";
    echo -e "特别注意 config.json 中的 \e[1;37;44mechDohServer\e[0m 设置, 如还没设置 CF 解释 ECH 的 WORKERS, 请先屏蔽它。具体查看 \e[1;37;44mv5-result\e[0m 项目。";
    echo -e "\e[1;31;43m安全提示: config.json 中的 UUID 是 VLESS 的唯一认证凭据，请务必自行修改为私有 UUID（同步更新 v5_conf.json 与服务端配置），并通过 scp 等安全方式分发给客户端，切勿放入静态目录或公开分发。\e[0m";
    echo
fi
# 安全加固：config.json 含 VLESS UUID 认证凭据，显式收紧为仅属主可读写；
# 对已存在/从静态目录迁移来的文件同样收紧（修复历史部署遗留的 644 全局可读权限）
chmod 600 "$CLIENT_CONFIG"

# ==============================================================
# 后续原有的服务生成与启动逻辑
# ==============================================================

# 生成前端服务自动化启动文件, 将服务内容定义为变量
SERVICE_TEMPLATE=$(cat <<EOF
# 直接编辑系统服务文件
# sudo nano /usr/lib/systemd/system/webServer.service

[Unit]
Description=Go Multi-Domain Web Server
After=network.target
# 崩溃-重启退避：60 秒窗口内最多允许 5 次重启，避免配置错误时无限快速重启
StartLimitIntervalSec=60
StartLimitBurst=5

[Service]
# 安全加固：以专用非 root 用户运行，仅保留绑定 80/443 端口所需的最小权限。
# 首次部署需先创建该用户（系统账号、不可登录）：
#   sudo useradd -r -s /usr/sbin/nologin webserver
# 并调整部署目录属主（含 client/ 凭据目录、certs/ 私钥目录，权限仍由 chmod 600 收紧）：
#   sudo chown -R webserver:webserver /usr/local/myserver
User=webserver
# 仅授予绑定 80/443 特权端口所需的 CAP_NET_BIND_SERVICE，不保留其他 root 能力
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
# 禁止通过 setuid 等提权，防止进程被利用获取更高权限
NoNewPrivileges=true
# /usr、/boot、/etc 只读，防止被篡改；webServer 部署在 /usr/local 下，
# 运行期需写 autocerts/、日志、Cloudflare IP 缓存，故单独放行该目录
ProtectSystem=full
ReadWritePaths=$WEBSERVER_DIR
# 独立的 /tmp 命名空间，防止与其他进程互相窥探临时文件
PrivateTmp=true
# 你的程序存放的目录
WorkingDirectory=$WEBSERVER_DIR
# 程序执行路径
ExecStart=$WEBSERVER_DIR/webServer
# 崩溃后自动重启，重启前等待 5 秒（退避，避免崩溃循环打满 CPU/日志）
Restart=always
RestartSec=5s

[Install]
WantedBy=multi-user.target
EOF
)

FILE_A="$WEBSERVER_DIR/webServer.service"
FILE_B="/usr/lib/systemd/system/webServer.service"

if [ ! -f "$FILE_A" ]; then
    echo "$SERVICE_TEMPLATE" > "$FILE_A"    
    echo "已在 $FILE_A 生成服务文件"    
else
    echo "文件 $FILE_A 已存在，跳过"    
fi

if [ ! -f "$FILE_B" ]; then
    echo "$SERVICE_TEMPLATE" > "$FILE_B"   
    echo "已在 $FILE_B 生成系统服务文件"    
else
    echo "文件 $FILE_B 已存在，跳过"    
fi

# 生成 v5-result 服务自动化启动文件, 将服务内容定义为变量
V5_TEMPLATE=$(cat <<EOF
# 直接编辑系统服务文件
# sudo nano /usr/lib/systemd/system/v5-result.service

[Unit]
Description=Go Multi-Domain v5-result
After=network.target
# 崩溃-重启退避：60 秒窗口内最多允许 5 次重启，避免配置错误时无限快速重启
StartLimitIntervalSec=60
StartLimitBurst=5

[Service]
# 安全加固：以专用非 root 用户运行（deploy.sh 已创建 webserver 用户并 chown 部署目录）。
# v5-result 仅监听 127.0.0.1:10001（非特权端口），不需要特权端口或原始套接字，
# 不保留任何 capability，最小化后端被入侵时的影响面
User=webserver
# 空集：不保留任何 root 能力
CapabilityBoundingSet=
# 禁止通过 setuid 等提权，防止进程被利用获取更高权限
NoNewPrivileges=true
# /usr、/boot、/etc 只读，防止被篡改；v5-result 部署在 /usr/local 下，
# 运行期需读写自身目录（配置、日志），故单独放行该目录
ProtectSystem=full
ReadWritePaths=$V5RESULT_DIR
# 独立的 /tmp 命名空间，防止与其他进程互相窥探临时文件
PrivateTmp=true
# 你的程序存放的目录
WorkingDirectory=$V5RESULT_DIR
# 程序执行路径
ExecStart=$V5RESULT_DIR/v5-result run -c v5_conf.json
# 崩溃后自动重启，重启前等待 5 秒（退避，避免崩溃循环打满 CPU/日志）
Restart=always
RestartSec=5s

[Install]
WantedBy=multi-user.target
EOF
)

FILE_C="$V5RESULT_DIR/v5-result.service"
FILE_D="/usr/lib/systemd/system/v5-result.service"

if [ ! -f "$FILE_C" ]; then
    echo "$V5_TEMPLATE" > "$FILE_C"    
    echo "已在 $FILE_C 生成服务文件"   
else
    echo "文件 $FILE_C 已存在，跳过"   
fi

if [ ! -f "$FILE_D" ]; then
    echo "$V5_TEMPLATE" > "$FILE_D"   
    echo "已在 $FILE_D 生成系统服务文件"   
else
    echo "文件 $FILE_D 已存在，跳过"   
fi

echo
# 安全加固：创建专用非 root 用户运行 webServer（幂等：已存在则跳过），
# 并将部署目录属主调整为 webserver，使其能读写 autocerts/、日志、
# Cloudflare IP 缓存及 client/ 凭据、certs/ 私钥（权限仍由 chmod 600 收紧）。
# v5-result 同样以 webserver 用户运行（见 V5_TEMPLATE），chown 一并覆盖其目录，
# 使其能读写自身配置与日志。
if ! id -u webserver >/dev/null 2>&1; then
    useradd -r -s /usr/sbin/nologin webserver
    echo "已创建系统用户 webserver（nologin，不可登录）"
fi
chown -R webserver:webserver "$BASE_DIR"
echo "已将 $BASE_DIR 属主调整为 webserver:webserver"

# certs 为可选目录：仅当脚本同目录存在 certs 且目标目录尚无 certs 时才复制。
# 必须在服务启动之前完成：CDN 模式下 webServer 对证书缺失会 fail-fast 退出，
# 若先 start 后复制，systemctl start 失败会被 set -e 终止脚本，
# 导致证书复制与末尾 restart 永不执行、服务卡在 failed 状态
if [ -d "$SCRIPT_DIR/certs" ] && [ ! -d "$WEBSERVER_DIR/certs" ]; then
    cp -r "$SCRIPT_DIR/certs" "$WEBSERVER_DIR/"
    # 安全加固：私钥仅属主可读写，避免多用户主机上被其他本地用户读走
    # （目录中可能没有 .key 文件，chmod 失败不视为部署失败）
    chmod 600 "$WEBSERVER_DIR/certs/"*.key 2>/dev/null || true
    # certs 由 root 复制，需重新归属 webserver，否则以非 root 运行的 webServer 无法读取私钥
    chown -R webserver:webserver "$WEBSERVER_DIR/certs"
    echo "已将本地证书复制到 $WEBSERVER_DIR/certs（私钥权限已设为 600）";
fi
# CDN 模式下证书缺失是已知的高频失败原因，提前给出明确提示，
# 便于定位随后的 systemctl start 失败（webServer fail-fast 退出）。
# 目录存在但为空（无证书文件）同样会触发 fail-fast，一并警告
if [ "$USE_CDN" = true ] && [ -z "$(ls -A "$WEBSERVER_DIR/certs" 2>/dev/null)" ]; then
    echo "警告: CDN 模式下 $WEBSERVER_DIR/certs 缺失或为空，webServer 将因证书缺失启动失败" >&2
fi

echo "正在设置系统服务...";
systemctl daemon-reload

systemctl enable webServer
systemctl start webServer
systemctl enable v5-result
systemctl start v5-result

echo "------------------------------------------------";
echo "部署完成！";
echo
echo -e "请根据生成的服务文件说明，使用 systemctl 管理服务的启动、停止和开机自启。脚本运行时\e[1;37;44m已运行\e[0m相关命令启动。";
echo
echo -e "如果需要修改前端服务配置，请编辑 /usr/local/myserver/webServer/\e[1;37;44mserver_conf.json\e[0m 文件。";
echo -e "如果需要修改 v5-result 服务配置，请编辑 /usr/local/myserver/v5-result/\e[1;37;44mv5_conf.json\e[0m 文件。";
echo 
echo -e "请将 /usr/local/myserver/webServer/html/windows/\e[1;37;44mv5-result-windows.exe、geosite.dat 文件复制到 Windows 客户端\e[0m上, 并在 Windows 上使用相应的命令行工具运行它。";
echo -e "Android 客户端文件位于 /usr/local/myserver/webServer/html/android/\e[1;37;44mv5-result-android\e[0m，可通过 http://yourdomain.com/android/v5-result-android 下载。";
echo -e "其他下载文件可以通过指向服务器的域名访问 \e[1;37;44mhttp://yourdomain.com/windows/\e[0m 来获取, 也可以直接从服务器上复制。";
echo -e "\e[1;31;43m注意: 客户端配置文件 config.json（含 VLESS UUID 认证凭据）位于 /usr/local/myserver/webServer/client/ 目录，不在静态目录内、无法公开下载，请通过 scp 等安全方式复制到客户端。\e[0m";
echo -e "在 Windows 上运行 v5-result-windows.exe 的命令示例: \e[1;37;44mv5-result-windows.exe run -c config.json\e[0m";
echo -e "可以将 v5-result-windows.exe \e[1;37;44m生成快捷方式\e[0m, 在属性->目标行末添加参数\e[1;37;44m run\e[0m, 以便在 Windows 上直接双击运行服务。";
echo "v5-result-windows.exe 的配置文件为同目录下的 config.json。";
echo -e "\e[1;31;43m安全提示: UUID 是 VLESS 的唯一认证凭据，泄露即等于把代理开放给所有人。请修改 config.json 与 v5_conf.json 中的 UUID 为私有值；若 UUID 已泄露，请立即更换并重启 v5-result 服务与客户端。\e[0m";
echo "------------------------------------------------";
# 注意：server_conf.json 与 v5_conf.json 已在前面直接生成到目标部署目录，
# 此处不能再从脚本目录无条件 cp 覆盖（会丢失用户交互输入的域名/UUID）。
# certs 复制已提前到服务启动之前（见上文"正在设置系统服务"之前），
# 此处 restart 用于加载本次部署新下载的二进制；若 CDN 模式下证书仍缺失，
# webServer 会 fail-fast，restart 失败由 set -e 终止并暴露问题
systemctl restart webServer
systemctl restart v5-result