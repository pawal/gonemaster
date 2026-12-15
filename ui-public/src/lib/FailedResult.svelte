<script>
  import { t } from "../i18n.js";

  let { domain = "", onnewtest } = $props();
</script>

<div class="card stack" data-testid="failed-view">
  <h2>{$t("pub.failed_heading")}</h2>
  <p>{$t("pub.failed_body", { domain })}</p>
  <button type="button" onclick={onnewtest} data-testid="new-test-button">
    {$t("pub.expired_new_test")}
  </button>
</div>
