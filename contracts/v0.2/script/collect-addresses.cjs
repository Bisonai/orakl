// Collects deployed addresses from ./addresses/<chain>/*.json into
// ./addresses/feeds.json (data feeds) and ./addresses/core.json (FeedRouter, SubmissionProxy).
//
// Only pairs present in the live config (orakl-config <chain>_feeds.json) are
// published, so removing a pair from orakl-config drops it here on next run.
//
// Config source: with GH_TOKEN set (a token that can read Bisonai/orakl-config),
// the GitHub contents API at CONFIG_REF (default master); otherwise CONFIG_BASE_URL.
//
// Usage:
//   node ./script/collect-addresses.cjs          # write files
//   node ./script/collect-addresses.cjs --check  # exit 1 if files are out of date
const path = require("node:path");
const fs = require("node:fs");

const CONFIG_BASE_URL = process.env.CONFIG_BASE_URL || "https://config.orakl.network";
const GH_TOKEN = process.env.GH_TOKEN || "";
const CONFIG_REF = process.env.CONFIG_REF || "master";
const Chains = ["mainnet", "kairos"];
const addressesPath = path.join(__dirname, "../addresses/");

const fetchConfig = async (chain) => {
  const path = `${chain}_feeds.json`;
  const url = GH_TOKEN
    ? `https://api.github.com/repos/Bisonai/orakl-config/contents/${path}?ref=${encodeURIComponent(CONFIG_REF)}`
    : `${CONFIG_BASE_URL}/${path}`;
  const headers = GH_TOKEN
    ? { Authorization: `Bearer ${GH_TOKEN}`, Accept: "application/vnd.github.raw+json", "X-GitHub-Api-Version": "2022-11-28" }
    : {};
  const res = await fetch(url, { headers });
  if (!res.ok) {
    throw new Error(`Failed to fetch ${url}: ${res.status}`);
  }
  const data = await res.json();
  if (!Array.isArray(data) || data.length === 0) {
    throw new Error(`Unexpected config at ${url}`);
  }
  return data;
};

const toTag = (numFeeds) =>
  numFeeds > 8 ? "premium" : numFeeds > 5 ? "standard" : numFeeds > 1 ? "basic" : "single";

const convertContractType = (contractType) => {
  if (contractType == "Feed") {
    return "feed";
  } else if (contractType == "FeedProxy") {
    return "proxy";
  } else {
    return "unknown";
  }
};

const readAddresses = (chain) => {
  const dir = path.join(addressesPath, chain);
  const feeds = {};
  const others = {};

  for (const file of fs.readdirSync(dir).sort()) {
    if (path.extname(file) !== ".json") {
      continue;
    }
    const { address } = JSON.parse(fs.readFileSync(path.join(dir, file), "utf8"));
    let contractName = path.basename(file, ".json").replace(" ", "");

    if (contractName.startsWith("Feed") && contractName.includes("_")) {
      const [contractType, pairName] = contractName.split("_");
      feeds[pairName] = feeds[pairName] || {};
      feeds[pairName][convertContractType(contractType)] = address;
    } else {
      const splitted = contractName.split("_");
      if (splitted.length > 1) {
        splitted.pop();
        contractName = splitted.join("_");
      }
      others[contractName] = address;
    }
  }

  return { feeds, others };
};

const sortKeys = (obj) =>
  Object.fromEntries(Object.keys(obj).sort().map((k) => [k, obj[k]]));

const collect = async () => {
  const configs = {};
  for (const chain of Chains) {
    configs[chain] = new Map((await fetchConfig(chain)).map((c) => [c.name, c]));
  }

  const feeds = {};
  const others = {};

  for (const chain of Chains) {
    const deployed = readAddresses(chain);

    for (const [pairName, addresses] of Object.entries(deployed.feeds)) {
      if (!configs[chain].has(pairName)) {
        continue;
      }
      feeds[pairName] = feeds[pairName] || {};
      feeds[pairName][chain] = addresses;
    }

    others[chain] = sortKeys(deployed.others);
  }

  for (const [pairName, entry] of Object.entries(feeds)) {
    const config = configs.mainnet.get(pairName) || configs.kairos.get(pairName);
    const result = { tag: toTag(config.feeds.length) };
    for (const chain of Chains) {
      if (entry[chain]) {
        result[chain] = { ...entry[chain] };
        // heartbeat: max seconds between onchain updates (config submitInterval)
        const submitInterval = configs[chain].get(pairName).submitInterval;
        if (Number.isFinite(submitInterval) && submitInterval > 0) {
          result[chain].heartbeat = submitInterval / 1000;
        }
      }
    }
    feeds[pairName] = result;
  }

  return { feeds: sortKeys(feeds), others };
};

async function main() {
  const check = process.argv.includes("--check");
  const { feeds, others } = await collect();

  const outputs = {
    "feeds.json": JSON.stringify(feeds, null, 2) + "\n",
    "core.json": JSON.stringify(others, null, 2) + "\n",
  };

  let stale = false;
  for (const [file, content] of Object.entries(outputs)) {
    const filePath = path.join(addressesPath, file);
    if (check) {
      const current = fs.existsSync(filePath) ? fs.readFileSync(filePath, "utf8") : "";
      if (current !== content) {
        console.error(`${file} is out of date; run node ./script/collect-addresses.cjs`);
        stale = true;
      }
    } else {
      fs.writeFileSync(filePath, content);
    }
  }

  if (stale) {
    process.exitCode = 1;
  }
}

main().catch((error) => {
  console.error(error);
  process.exitCode = 1;
});
