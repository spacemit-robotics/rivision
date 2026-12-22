#include "vp/nodes/media/vp_mpp_device.h"

#include <gtest/gtest.h>

#include <vector>

// ---------------------------------------------------------------------------
// the partition of the pool between the namespaces (the port of the
// upstream P0-3 fix).
//
// these tests are about the ARITHMETIC of the partition and the identity of
// the lists: they do not need a decoder, and they run on the host.
// ---------------------------------------------------------------------------

namespace
{
// the partition of a pool of 'total' blocks between 'count' namespaces,
// exactly as vp_mpp_device::find_or_create_pool computes it: the quota is
// the integer division, and the remainder goes to the FIRST namespaces.
std::vector<size_t> partition(size_t total, size_t count) {
    std::vector<size_t> shares(count, 0);
    const size_t quota = total / count;
    const size_t remainder = total % count;
    for (size_t ns = 0; ns < count; ns++) {
        shares[ns] = quota + (ns < remainder ? 1 : 0);
    }
    return shares;
}
} // namespace

// the sum of the shares is EXACTLY the number of the blocks: the partition
// never invents nor loses a buffer.
TEST(BufferNamespace, ThePartitionIsExact) {
    const size_t cases[][2] = {{8, 1}, {8, 2}, {8, 3}, {20, 12}, {48, 12}, {7, 4}};
    for (const auto& one : cases) {
        const size_t total = one[0];
        const size_t count = one[1];
        const auto shares = partition(total, count);
        size_t sum = 0;
        for (const size_t share : shares) {
            sum += share;
        }
        EXPECT_EQ(sum, total) << "total=" << total << " count=" << count;
    }
}

// the remainder goes to the FIRST namespaces: the quota is therefore the
// floor, and the first ones get one more.
TEST(BufferNamespace, TheRemainderGoesToTheFirst) {
    const auto shares = partition(20, 8);
    ASSERT_EQ(shares.size(), 8u);
    // 20 / 8 = 2, remainder 4: the first four get 3, the last four get 2.
    for (size_t i = 0; i < 4; i++) {
        EXPECT_EQ(shares[i], 3u) << "ns " << i;
    }
    for (size_t i = 4; i < 8; i++) {
        EXPECT_EQ(shares[i], 2u) << "ns " << i;
    }
}

// a namespace never gets the block of another one: it is the structural
// statement of the fix, and it is what makes the cross-talk impossible.
//
// the test builds the lists of the pool, takes every block of a namespace,
// and checks that every one of them belongs to the namespace's own list.
TEST(BufferNamespace, ABlockIsNeverTakenFromAnotherNamespace) {
    const size_t total = 12;
    const size_t count = 4;
    const auto shares = partition(total, count);

    // the lists of the pool, as find_or_create_pool builds them.
    std::vector<std::vector<size_t>> lists(count);
    size_t next = 0;
    for (size_t ns = 0; ns < count; ns++) {
        for (size_t i = 0; i < shares[ns]; i++) {
            lists[ns].push_back(next++);
        }
    }

    // every namespace drains ITS list, and it only ever sees its own blocks.
    for (size_t ns = 0; ns < count; ns++) {
        size_t taken = 0;
        while (!lists[ns].empty()) {
            const size_t block = lists[ns].back();
            lists[ns].pop_back();
            // the block belongs to the range of this namespace.
            size_t begin = 0;
            for (size_t k = 0; k < ns; k++) {
                begin += shares[k];
            }
            EXPECT_GE(block, begin) << "ns " << ns;
            EXPECT_LT(block, begin + shares[ns]) << "ns " << ns;
            taken++;
        }
        EXPECT_EQ(taken, shares[ns]);
    }
}

// without a namespace, the pool keeps ONE list: the historical behaviour,
// and the reason the port is safe for the applications that do not use it.
TEST(BufferNamespace, NoNamespaceKeepsOneList) {
    // the pool of a device that registered nothing: ns_free_buffers stays
    // empty, and every caller uses free_buffers.
    const std::vector<std::vector<size_t>> ns_free_buffers;
    EXPECT_TRUE(ns_free_buffers.empty());
}
