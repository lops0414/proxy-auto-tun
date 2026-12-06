// Minimal WFP ALE_AUTH_CONNECT_V4 PERMIT filter test.
// Usage: wfp-permit-test.exe <exe-path> [seconds]
// Build (elevated not required for build):
//   call vcvars64.bat
//   cl /W4 wfp-permit-test.c /link fwpuclnt.lib

#include <windows.h>
#include <fwpmu.h>
#include <stdio.h>

static void print_error(const char *what, DWORD err) {
    wprintf(L"%hs failed: %lu\n", what, err);
}

int wmain(int argc, wchar_t **argv) {
    setvbuf(stdout, NULL, _IONBF, 0);
    if (argc < 2) {
        wprintf(L"usage: %s <exe-path> [seconds]\n", argv[0]);
        return 2;
    }
    DWORD seconds = (argc >= 3) ? (DWORD)_wtoi(argv[2]) : 120;

    FWPM_SESSION0 session = {0};
    session.flags = FWPM_SESSION_FLAG_DYNAMIC;

    HANDLE engine = NULL;
    DWORD err = FwpmEngineOpen0(NULL, RPC_C_AUTHN_WINNT, NULL, &session, &engine);
    if (err != ERROR_SUCCESS) {
        print_error("FwpmEngineOpen0", err);
        return 1;
    }

    FWP_BYTE_BLOB *appId = NULL;
    err = FwpmGetAppIdFromFileName0(argv[1], &appId);
    if (err != ERROR_SUCCESS) {
        print_error("FwpmGetAppIdFromFileName0", err);
        FwpmEngineClose0(engine);
        return 1;
    }

    FWPM_FILTER0 filter = {0};
    filter.displayData.name = L"pxt-wfp-permit-test";
    filter.layerKey = FWPM_LAYER_ALE_AUTH_CONNECT_V4;
    filter.subLayerKey = FWPM_SUBLAYER_UNIVERSAL;
    filter.weight.type = FWP_EMPTY;
    filter.action.type = FWP_ACTION_PERMIT;

    FWPM_FILTER_CONDITION0 cond = {0};
    cond.fieldKey = FWPM_CONDITION_ALE_APP_ID;
    cond.matchType = FWP_MATCH_EQUAL;
    cond.conditionValue.type = FWP_BYTE_BLOB_TYPE;
    cond.conditionValue.byteBlob = appId;
    filter.numFilterConditions = 1;
    filter.filterCondition = &cond;

    UINT64 filterId = 0;
    err = FwpmFilterAdd0(engine, &filter, NULL, &filterId);
    if (err != ERROR_SUCCESS) {
        print_error("FwpmFilterAdd0", err);
        FwpmFreeMemory0((void **)&appId);
        FwpmEngineClose0(engine);
        return 1;
    }

    wprintf(L"PERMIT filter added: id=%llu app=%s seconds=%lu\n",
            (unsigned long long)filterId, argv[1], seconds);
    wprintf(L"dynamic WFP session; filter disappears when this process exits\n");
    Sleep(seconds * 1000);

    FwpmFilterDeleteById0(engine, filterId);
    FwpmFreeMemory0((void **)&appId);
    FwpmEngineClose0(engine);
    wprintf(L"filter removed\n");
    return 0;
}
